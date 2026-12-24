package orchestrator

import (
	"context"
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
	PowerCycle(ctx context.Context, n Node) error
	// Observe returns the furthest install stage seen for this node.
	Observe(ctx context.Context, n Node) (Stage, error)
}

// FakeExecutor is a deterministic in-memory executor for tests. Each node
// advances one Observe stage per call (none→dhcp→imaging→done). Hostnames in
// FailPreflight fail their Preflight call.
type FakeExecutor struct {
	mu            sync.Mutex
	observeCalls  map[string]int
	bootDisk      map[string]bool // machine IDs SetBootDisk was issued for
	bootCalls     []BootCall      // every boot-device call, in order
	FailPreflight map[string]bool
	StepsToDone   int // Observe calls before reaching done (default 3)
	// BootDiskErr fails SetBootDisk for these machine IDs, after BootDiskDelay.
	BootDiskErr   map[string]error
	BootDiskDelay time.Duration
	// LogCalls logs each boot-device call (--simulate).
	LogCalls bool
}

// BootCall is one recorded boot-device call: Device is "pxe" or "disk".
type BootCall struct {
	MachineID string
	Device    string
}

func NewFakeExecutor() *FakeExecutor {
	return &FakeExecutor{observeCalls: map[string]int{}, bootDisk: map[string]bool{}, FailPreflight: map[string]bool{}, BootDiskErr: map[string]error{}, StepsToDone: 3}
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

func (f *FakeExecutor) SetBootPXE(_ context.Context, n Node) error {
	f.recordBoot(n, "pxe")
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
	return nil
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
