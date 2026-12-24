package orchestrator

import (
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// newResetManager builds a Manager with a short boot-reset schedule.
func newResetManager(t *testing.T, exec *FakeExecutor, verify time.Duration, attempts int) *Manager {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exec.StepsToDone = 1 << 30
	m := NewManager(store, exec, Config{PollInterval: time.Millisecond, StageTimeout: 5 * time.Second,
		BootResetVerify: verify, BootResetAttempts: attempts})
	t.Cleanup(m.StopAll)
	return m
}

func startArmed(t *testing.T, m *Manager, cluster string) {
	t.Helper()
	if _, err := m.Start(cluster, []Node{{Hostname: "n1", MachineID: "m1"}}, "n1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, cluster, "n1", StateNetbooting)
}

func nodeMessage(m *Manager, cluster string) string {
	d, err := m.Status(cluster)
	if err != nil || d.Nodes["n1"] == nil {
		return ""
	}
	return d.Nodes["n1"].Message
}

// A boot-device write the BMC drops (server in POST) is seen on read-back and
// written again until it holds.
func TestCancelReappliesLostBootDiskWrite(t *testing.T) {
	exec := NewFakeExecutor()
	exec.LoseBootDisk["m1"] = 1
	m := newResetManager(t, exec, 10*time.Millisecond, 4)
	startArmed(t, m, "cl")

	m.Cancel("cl")

	waitUntil(t, func() bool { return exec.BootReads("m1") >= 2 })
	time.Sleep(60 * time.Millisecond)
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 2 || r != 2 {
		t.Fatalf("want 2 disk writes and 2 read-backs, got %d and %d", w, r)
	}
	if f, _ := exec.ReadBootFlags(nil, Node{MachineID: "m1"}); f.Device != "disk" {
		t.Fatalf("boot device ended on %q, want disk", f.Device)
	}
	if msg := nodeMessage(m, "cl"); msg != "deploy cancelled by operator" {
		t.Fatalf("confirmed reset changed the node message: %q", msg)
	}
}

// A write that never holds is retried a bounded number of times, the node says
// so, and Cancel does not wait for any of it.
func TestCancelBootDiskNeverSticks(t *testing.T) {
	exec := NewFakeExecutor()
	exec.LoseBootDisk["m1"] = 1 << 30
	m := newResetManager(t, exec, 10*time.Millisecond, 3)
	startArmed(t, m, "cl")

	start := time.Now()
	m.Cancel("cl")
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Fatalf("cancel waited on the boot-device reset: %s", took)
	}
	if d, _ := m.Status("cl"); d.Nodes["n1"].ErrCode != ErrCancelled {
		t.Fatalf("node not cancelled at once: %s", d.Nodes["n1"].ErrCode)
	}

	waitUntil(t, func() bool { return strings.Contains(nodeMessage(m, "cl"), "could not be confirmed on disk") })
	time.Sleep(60 * time.Millisecond)
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 3 || r != 3 {
		t.Fatalf("want 3 disk writes and 3 read-backs, got %d and %d", w, r)
	}
	msg := nodeMessage(m, "cl")
	if !strings.HasPrefix(msg, "deploy cancelled by operator") || !strings.Contains(msg, "set it on the BMC before the next power-on") {
		t.Fatalf("node message = %q", msg)
	}
	if d, _ := m.Status("cl"); d.Nodes["n1"].ErrCode != ErrCancelled {
		t.Fatalf("error code changed to %s", d.Nodes["n1"].ErrCode)
	}
}

// A newer deploy of the same cluster owns the boot device: the old run's reset
// stops writing.
func TestBootResetStopsForNewerDeploy(t *testing.T) {
	exec := NewFakeExecutor()
	exec.LoseBootDisk["m1"] = 1 << 30
	m := newResetManager(t, exec, 80*time.Millisecond, 5)
	startArmed(t, m, "cl")

	m.Cancel("cl")
	waitDiskCalls(t, exec, "m1", 1)
	startArmed(t, m, "cl") // newer run, armed for the network again

	time.Sleep(400 * time.Millisecond) // past every remaining attempt of the old run
	if w := diskCalls(exec)["m1"]; w != 1 {
		t.Fatalf("old run wrote the boot device %d time(s) after the newer deploy started", w-1)
	}
	if r := exec.BootReads("m1"); r != 0 {
		t.Fatalf("old run read the boot device %d time(s) after the newer deploy started", r)
	}
	if f, _ := exec.ReadBootFlags(nil, Node{MachineID: "m1"}); f.Device != "pxe" {
		t.Fatalf("newer run's boot device is %q, want pxe", f.Device)
	}
	if msg := nodeMessage(m, "cl"); msg != "" {
		t.Fatalf("old run wrote on the newer run's node: %q", msg)
	}
}

// An inspect of the same server started meanwhile owns its boot device too.
func TestBootResetStopsForInspect(t *testing.T) {
	exec := NewFakeExecutor()
	exec.LoseBootDisk["m1"] = 1 << 30
	m := newResetManager(t, exec, 80*time.Millisecond, 5)
	startArmed(t, m, "cl")

	m.Cancel("cl")
	waitDiskCalls(t, exec, "m1", 1)
	if err := m.StartInspect([]Node{{MachineID: "m1"}}, nil, ""); err != nil {
		t.Fatal(err)
	}

	time.Sleep(400 * time.Millisecond)
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 1 || r != 0 {
		t.Fatalf("deploy reset touched a server under inspect: %d disk writes, %d reads", w, r)
	}
	if msg := nodeMessage(m, "cl"); msg != "deploy cancelled by operator" {
		t.Fatalf("node message = %q", msg)
	}
}

// The normal case: one write, one confirming read.
func TestCancelBootDiskConfirmedFirstTime(t *testing.T) {
	exec := NewFakeExecutor()
	m := newResetManager(t, exec, 10*time.Millisecond, 4)
	startArmed(t, m, "cl")

	m.Cancel("cl")

	waitUntil(t, func() bool { return exec.BootReads("m1") >= 1 })
	time.Sleep(80 * time.Millisecond)
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 1 || r != 1 {
		t.Fatalf("want exactly 1 disk write and 1 read-back, got %d and %d", w, r)
	}
	if msg := nodeMessage(m, "cl"); msg != "deploy cancelled by operator" {
		t.Fatalf("node message = %q", msg)
	}
}

// After a driver restart, nodes that were armed for the network get the same
// reset when their BMC details are supplied; the rest are told.
func TestRestartResetsBootDeviceOfInterruptedNodes(t *testing.T) {
	exec := NewFakeExecutor()
	exec.LoseBootDisk["m2"] = 1
	m := newResetManager(t, exec, 10*time.Millisecond, 4)
	if err := m.store.Save(&Deploy{ClusterID: "cr", Master: "n1", Nodes: map[string]*NodeDeploy{
		"n1": {Hostname: "n1", MachineID: "m1", State: StateDone},
		"n2": {Hostname: "n2", MachineID: "m2", State: StateNetbooting},
		"n3": {Hostname: "n3", MachineID: "m3", State: StateWaiting},   // already on disk
		"n4": {Hostname: "n4", MachineID: "m4", State: StateRestoring}, // no BMC details
		"n5": {Hostname: "n5", MachineID: "m5", State: StateError, ErrCode: ErrPXETimeout},
	}}); err != nil {
		t.Fatal(err)
	}
	m.RecoverInterrupted()

	m.ResetBootAfterRestart("cr", []Node{
		{Hostname: "n1", MachineID: "m1"}, {Hostname: "n2", MachineID: "m2"},
		{Hostname: "n3", MachineID: "m3"}, {Hostname: "n5", MachineID: "m5"},
	})

	waitUntil(t, func() bool { return exec.BootReads("m2") >= 2 })
	waitUntil(t, func() bool {
		d, _ := m.Status("cr")
		return strings.Contains(d.Nodes["n4"].Message, "could not be confirmed on disk")
	})
	time.Sleep(60 * time.Millisecond)
	got := diskCalls(exec)
	if got["m2"] != 2 || len(got) != 1 {
		t.Fatalf("want 2 disk writes for the interrupted armed node only, got %v", got)
	}
	d, _ := m.Status("cr")
	if msg := d.Nodes["n2"].Message; msg != interruptedMsg {
		t.Fatalf("confirmed node message changed: %q", msg)
	}
	if nd := d.Nodes["n4"]; nd.ErrCode != ErrInterrupted || !strings.HasPrefix(nd.Message, interruptedMsg) {
		t.Fatalf("n4 = %s %q", nd.ErrCode, nd.Message)
	}
	// Once only.
	m.ResetBootAfterRestart("cr", []Node{{Hostname: "n2", MachineID: "m2"}})
	time.Sleep(60 * time.Millisecond)
	if n := diskCalls(exec)["m2"]; n != 2 {
		t.Fatalf("second call reset again: %d disk writes", n)
	}
}

// A BMC that drops the valid bit after its timeout leaves a flag the next POST
// ignores. The param-5-only write ends there and must not count as confirmed.
func TestBootResetUnconfirmedWhenValidBitTimesOut(t *testing.T) {
	exec := NewFakeExecutor()
	exec.ValidTimeout = 15 * time.Millisecond
	exec.LegacyBootWrite = true
	m := newResetManager(t, exec, 50*time.Millisecond, 2)
	startArmed(t, m, "cl")

	m.Cancel("cl")

	waitUntil(t, func() bool { return strings.Contains(nodeMessage(m, "cl"), "could not be confirmed on disk") })
	if msg := nodeMessage(m, "cl"); !strings.Contains(msg, "disk, valid bit clear (boot flags 6008000000)") {
		t.Fatalf("node message does not name the cleared valid bit: %q", msg)
	}
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 2 || r != 2 {
		t.Fatalf("want 2 disk writes and 2 read-backs, got %d and %d", w, r)
	}
}

// The driver's write tells the BMC to keep the valid bit (parameter 3), so the
// same BMC still holds a valid disk flag past the timeout.
func TestBootResetConfirmedPastValidTimeout(t *testing.T) {
	exec := NewFakeExecutor()
	exec.ValidTimeout = 15 * time.Millisecond
	m := newResetManager(t, exec, 50*time.Millisecond, 2)
	startArmed(t, m, "cl")

	m.Cancel("cl")

	waitUntil(t, func() bool { return exec.BootReads("m1") >= 1 })
	time.Sleep(120 * time.Millisecond)
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 1 || r != 1 {
		t.Fatalf("want 1 disk write and 1 read-back, got %d and %d", w, r)
	}
	f, _ := exec.ReadBootFlags(nil, Node{MachineID: "m1"})
	if f.Device != "disk" || !f.Valid || f.Raw != "e008000000" {
		t.Fatalf("boot flags = %+v, want a valid disk flag", f)
	}
	if k := exec.ValidKeep("m1"); k != 0x1f {
		t.Fatalf("parameter 3 = %#x, want 0x1f", k)
	}
	if msg := nodeMessage(m, "cl"); msg != "deploy cancelled by operator" {
		t.Fatalf("node message = %q", msg)
	}
}

// A flag the BIOS used before the read-back reads none, the same as a wiped
// write: not confirmed, written again.
func TestBootResetRewritesAfterNoneRead(t *testing.T) {
	exec := NewFakeExecutor()
	m := newResetManager(t, exec, 60*time.Millisecond, 4)
	startArmed(t, m, "cl")

	m.Cancel("cl")
	waitDiskCalls(t, exec, "m1", 1)
	exec.ConsumeBootFlags("m1") // the POST in progress used the flag

	waitUntil(t, func() bool { return exec.BootReads("m1") >= 2 })
	time.Sleep(100 * time.Millisecond)
	if w, r := diskCalls(exec)["m1"], exec.BootReads("m1"); w != 2 || r != 2 {
		t.Fatalf("want 2 disk writes and 2 read-backs, got %d and %d", w, r)
	}
	if f, _ := exec.ReadBootFlags(nil, Node{MachineID: "m1"}); f.Device != "disk" || !f.Valid {
		t.Fatalf("boot flags = %+v, want a valid disk flag", f)
	}
}

// The write keeps the valid bit first, then sets the flags; a BMC that refuses
// parameter 3 still gets the flags.
func TestWriteBootFlagsSequence(t *testing.T) {
	var got [][]byte
	set := func(param byte, data ...byte) error {
		got = append(got, append([]byte{param}, data...))
		if param == 0x03 {
			return errors.New("parameter not supported")
		}
		return nil
	}
	keepErr, err := writeBootFlags(set, 0x08)
	if err != nil || keepErr == nil {
		t.Fatalf("writeBootFlags = %v, %v; want the parameter 3 error reported and the write ok", keepErr, err)
	}
	want := [][]byte{{0x03, 0x1f}, {0x05, 0xe0, 0x08, 0, 0, 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %x, want %x", got, want)
	}
}

func TestBootFlagsString(t *testing.T) {
	for raw, want := range map[string]string{
		"e008000000": "disk (boot flags e008000000)",
		"6008000000": "disk, valid bit clear (boot flags 6008000000)",
		"0000000000": "none (boot flags 0000000000)",
	} {
		b, _ := hex.DecodeString("0105" + raw)
		if f, _ := parseBootFlags(b); f.String() != want {
			t.Errorf("%s: %q, want %q", raw, f.String(), want)
		}
	}
}

func TestParseBootFlags(t *testing.T) {
	cases := []struct {
		resp   []byte
		device string
		valid  bool
		raw    string
	}{
		{[]byte{0x01, 0x05, 0xe0, 0x08, 0, 0, 0}, "disk", true, "e008000000"},
		{[]byte{0x01, 0x05, 0x60, 0x08, 0, 0, 0}, "disk", false, "6008000000"},
		{[]byte{0x01, 0x05, 0xe0, 0x04, 0, 0, 0}, "pxe", true, "e004000000"},
		{[]byte{0x01, 0x05, 0x00, 0x00, 0, 0, 0}, "none", false, "0000000000"},
	}
	for _, c := range cases {
		f, err := parseBootFlags(c.resp)
		if err != nil || f.Device != c.device || f.Valid != c.valid || f.Raw != c.raw {
			t.Errorf("parseBootFlags(%x) = %+v, %v; want %s valid=%v %s", c.resp, f, err, c.device, c.valid, c.raw)
		}
	}
	if _, err := parseBootFlags([]byte{0x01, 0x05}); err == nil {
		t.Error("short response accepted")
	}
}
