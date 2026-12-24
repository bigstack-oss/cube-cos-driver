package orchestrator

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// Executor performs the hardware side of a deploy. The real implementation
// talks IPMI + reads pxeserver logs; tests use FakeExecutor.
type Executor interface {
	Preflight(ctx context.Context, n Node) error
	SetBootPXE(ctx context.Context, n Node) error
	SetBootDisk(ctx context.Context, n Node) error
	// ReadBootFlags reads the boot device the BMC holds for the next boot.
	ReadBootFlags(ctx context.Context, n Node) (BootFlags, error)
	PowerCycle(ctx context.Context, n Node) error
	// Observe returns the furthest install stage seen for this node.
	Observe(ctx context.Context, n Node) (Stage, error)
}

// BootFlags is a BMC's boot-flags parameter as read back.
type BootFlags struct {
	Device string // "disk", "pxe", "none" or the raw selector
	Valid  bool   // not yet used by a boot
	Raw    string // parameter data, hex
}

func (f BootFlags) String() string {
	if f.Device != "none" && !f.Valid {
		return fmt.Sprintf("%s, valid bit clear (boot flags %s)", f.Device, f.Raw)
	}
	return fmt.Sprintf("%s (boot flags %s)", f.Device, f.Raw)
}

// OnDisk reports a disk flag the next boot will use.
func (f BootFlags) OnDisk() bool { return f.Device == "disk" && f.Valid }

// FakeExecutor is a deterministic in-memory executor for tests. Each node
// advances one Observe stage per call (none→dhcp→imaging→done). Hostnames in
// FailPreflight fail their Preflight call.
type FakeExecutor struct {
	mu            sync.Mutex
	observeCalls  map[string]int
	bootDisk      map[string]bool         // machine IDs SetBootDisk was issued for
	bootCalls     []BootCall              // every boot-device call, in order
	bmcs          map[string]*fakeBootBMC // boot options per machine ID
	bootReads     map[string]int          // ReadBootFlags calls per machine ID
	FailPreflight map[string]bool
	StepsToDone   int // Observe calls before reaching done (default 3)
	// BootDiskErr fails SetBootDisk for these machine IDs, after BootDiskDelay.
	BootDiskErr   map[string]error
	BootDiskDelay time.Duration
	// LoseBootDisk is how many SetBootDisk calls per machine ID the BMC accepts
	// and then clears, like a write that lands while the server is in POST.
	LoseBootDisk map[string]int
	// LogCalls logs each boot-device call (--simulate).
	LogCalls bool
	// ValidTimeout models a BMC that clears a boot flag's valid bit this long
	// after the write unless parameter 3 says to keep it. 0 = never.
	ValidTimeout time.Duration
	// LegacyBootWrite sends the boot flags without parameter 3.
	LegacyBootWrite bool
}

// fakeBootBMC is one machine's boot options.
type fakeBootBMC struct {
	flags     [5]byte // parameter 5
	validKeep byte    // parameter 3
	written   time.Time
}

// BootCall is one recorded boot-device call: Device is "pxe" or "disk".
type BootCall struct {
	MachineID string
	Device    string
}

func NewFakeExecutor() *FakeExecutor {
	return &FakeExecutor{observeCalls: map[string]int{}, bootDisk: map[string]bool{}, FailPreflight: map[string]bool{}, BootDiskErr: map[string]error{}, StepsToDone: 3,
		bmcs: map[string]*fakeBootBMC{}, bootReads: map[string]int{}, LoseBootDisk: map[string]int{}}
}

// BootDiskNodes returns the machine IDs SetBootDisk was issued for.
func (f *FakeExecutor) BootDiskNodes() map[string]bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]bool{}
	for k := range f.bootDisk {
		out[k] = true
	}
	return out
}

func (f *FakeExecutor) Preflight(_ context.Context, n Node) error {
	if f.FailPreflight[n.Hostname] {
		return &PreflightError{Host: n.Hostname}
	}
	return nil
}

// BootCalls returns every boot-device call so far, in order.
func (f *FakeExecutor) BootCalls() []BootCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]BootCall(nil), f.bootCalls...)
}

// logSafe strips line breaks so a stored value cannot forge a log line.
func logSafe(s string) string {
	s = strings.ReplaceAll(s, "\n", "")
	return strings.ReplaceAll(s, "\r", "")
}

func (f *FakeExecutor) recordBoot(n Node, dev string) {
	f.mu.Lock()
	f.bootCalls = append(f.bootCalls, BootCall{MachineID: n.MachineID, Device: dev})
	f.mu.Unlock()
	if f.LogCalls {
		log.Printf("fake executor: set boot device %s for %s (%s)", dev, logSafe(n.Hostname), logSafe(n.MachineID))
	}
}

// writeBoot sends the driver's boot-flag sequence to the machine's fake BMC.
// Call with f.mu held.
func (f *FakeExecutor) writeBoot(machineID string, dev byte) {
	b := f.bmcs[machineID]
	if b == nil {
		b = &fakeBootBMC{}
		f.bmcs[machineID] = b
	}
	set := func(param byte, data ...byte) error {
		switch param {
		case 0x03:
			b.validKeep = data[0]
		case 0x05:
			copy(b.flags[:], data)
			b.written = time.Now()
		}
		return nil
	}
	if f.LegacyBootWrite {
		set(0x05, 0xE0, dev, 0, 0, 0)
		return
	}
	writeBootFlags(set, dev)
}

func (f *FakeExecutor) SetBootPXE(_ context.Context, n Node) error {
	f.recordBoot(n, "pxe")
	f.mu.Lock()
	f.writeBoot(n.MachineID, 0x04)
	f.mu.Unlock()
	return nil
}

func (f *FakeExecutor) SetBootDisk(_ context.Context, n Node) error {
	f.recordBoot(n, "disk")
	if f.BootDiskDelay > 0 {
		time.Sleep(f.BootDiskDelay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.BootDiskErr[n.MachineID]; err != nil {
		return err
	}
	f.bootDisk[n.MachineID] = true
	f.writeBoot(n.MachineID, 0x08)
	if f.LoseBootDisk[n.MachineID] > 0 {
		f.LoseBootDisk[n.MachineID]--
		f.bmcs[n.MachineID].flags = [5]byte{}
	}
	return nil
}

// ConsumeBootFlags models the BIOS using the flag during POST: it reads none
// afterwards.
func (f *FakeExecutor) ConsumeBootFlags(machineID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.bmcs[machineID]; b != nil {
		b.flags = [5]byte{}
	}
}

// ValidKeep returns the machine's parameter 3 (valid bit clearing) byte.
func (f *FakeExecutor) ValidKeep(machineID string) byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.bmcs[machineID]; b != nil {
		return b.validKeep
	}
	return 0
}

func (f *FakeExecutor) ReadBootFlags(_ context.Context, n Node) (BootFlags, error) {
	f.mu.Lock()
	f.bootReads[n.MachineID]++
	var flags [5]byte
	if b := f.bmcs[n.MachineID]; b != nil {
		// The 60 s timeout of a real BMC, unless parameter 3 bit 3 is set.
		if f.ValidTimeout > 0 && b.validKeep&0x08 == 0 && time.Since(b.written) > f.ValidTimeout {
			b.flags[0] &^= 0x80
		}
		flags = b.flags
	}
	f.mu.Unlock()
	out, err := parseBootFlags(append([]byte{0x01, 0x05}, flags[:]...))
	if f.LogCalls {
		log.Printf("fake executor: read boot device of %s (%s): %s", logSafe(n.Hostname), logSafe(n.MachineID), out)
	}
	return out, err
}

// BootReads returns how many times a machine's boot device was read back.
func (f *FakeExecutor) BootReads(machineID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bootReads[machineID]
}
func (f *FakeExecutor) PowerCycle(_ context.Context, _ Node) error { return nil }

func (f *FakeExecutor) Observe(_ context.Context, n Node) (Stage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observeCalls[n.Hostname]++
	c := f.observeCalls[n.Hostname]
	steps := f.StepsToDone
	if steps <= 0 {
		steps = 3
	}
	switch {
	case c >= steps:
		return StageDone, nil
	case c >= steps-1:
		return StageImaging, nil
	case c >= 1:
		return StageDHCP, nil
	default:
		return StageNone, nil
	}
}

type PreflightError struct{ Host string }

func (e *PreflightError) Error() string { return "bmc preflight failed for " + e.Host }
