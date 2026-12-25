package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// logCapture collects the manager's log lines.
type logCapture struct {
	mu    sync.Mutex
	lines []string
}

func captureLog(m *Manager) *logCapture {
	c := &logCapture{}
	m.logf = func(format string, a ...any) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.lines = append(c.lines, fmt.Sprintf(format, a...))
	}
	return c
}

func (c *logCapture) matching(sub string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, l := range c.lines {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return out
}

// hintManager runs with a short no-check-in time and a node that never boots.
func hintManager(t *testing.T, cfg Config) *Manager {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	exec := NewFakeExecutor()
	exec.StepsToDone = 1 << 30 // the installer never checks in
	m := NewManager(store, exec, cfg)
	m.SetAdvertise([4]byte{192, 0, 2, 5}, 3001)
	t.Cleanup(m.StopAll)
	return m
}

func waitNode(t *testing.T, m *Manager, cluster, host, why string, ok func(*NodeDeploy) bool) *NodeDeploy {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last *NodeDeploy
	for time.Now().Before(deadline) {
		if d, err := m.Status(cluster); err == nil && d.Nodes[host] != nil {
			last = d.Nodes[host]
			if ok(last) {
				return last
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("%s: node = %+v", why, last)
	return nil
}

func TestNoCheckinHintDefaultsToFiveMinutes(t *testing.T) {
	if got := (Config{}).withDefaults().NoCheckinHint; got != 5*time.Minute {
		t.Fatalf("NoCheckinHint default = %s, want 5m", got)
	}
}

// A node with no check-in gets a message naming the advertised address; it is
// not an error, and the first check-in clears it.
func TestNoCheckinHint(t *testing.T) {
	for name, checkIn := range map[string]func(m *Manager){
		"preflight progress": func(m *Manager) { m.PreflightProgress("cl1", "cube-1") },
		"check-in":           func(m *Manager) { m.CheckIn("cl1", "cube-1") },
		"preflight report":   func(m *Manager) { m.PreflightReport("cl1", "cube-1", NodePreflight{Passed: false}) },
	} {
		t.Run(name, func(t *testing.T) {
			m := hintManager(t, Config{PollInterval: time.Millisecond, StageTimeout: time.Minute, NoCheckinHint: 30 * time.Millisecond})
			if _, err := m.Start("cl1", []Node{{Hostname: "cube-1", MachineID: "m1"}}, "cube-1", nil, false, "", false, false); err != nil {
				t.Fatal(err)
			}
			waitFor(t, m, "cl1", "cube-1", StateNetbooting)
			nd := waitNode(t, m, "cl1", "cube-1", "no hint after the set time", func(nd *NodeDeploy) bool { return nd.Message != "" })
			if nd.State != StateNetbooting || nd.ErrCode != "" {
				t.Fatalf("hint must not change the state: %s %s", nd.State, nd.ErrCode)
			}
			for _, want := range []string{"No check-in", "http://192.0.2.5:3001", "firewall", "port", "routing", "selected image"} {
				if !strings.Contains(nd.Message, want) {
					t.Errorf("hint %q does not mention %q", nd.Message, want)
				}
			}
			checkIn(m)
			nd = waitNode(t, m, "cl1", "cube-1", "state", func(nd *NodeDeploy) bool { return true })
			if strings.Contains(nd.Message, "No check-in") {
				t.Fatalf("hint not cleared by %s: %q", name, nd.Message)
			}
		})
	}
}

// PXE_TIMEOUT says what to check, with the advertised address.
func TestPXETimeoutNamesAdvertisedAddress(t *testing.T) {
	m := hintManager(t, Config{PollInterval: time.Millisecond, StageTimeout: 40 * time.Millisecond, BootResetVerify: time.Millisecond})
	if _, err := m.Start("cl1", []Node{{Hostname: "cube-1", MachineID: "m1"}}, "cube-1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, "cl1", "cube-1", StateError)
	d, _ := m.Status("cl1")
	nd := d.Nodes["cube-1"]
	if nd.ErrCode != ErrPXETimeout {
		t.Fatalf("code = %s", nd.ErrCode)
	}
	for _, want := range []string{"timed out waiting for install", "http://192.0.2.5:3001", "firewall", "selected image"} {
		if !strings.Contains(nd.Message, want) {
			t.Errorf("PXE_TIMEOUT text %q does not mention %q", nd.Message, want)
		}
	}
}

// Without an advertised address the text still says what to check.
func TestNoCheckinTextWithoutAdvertise(t *testing.T) {
	m := newTestManager(t, NewFakeExecutor())
	got := m.noCheckinAdvice()
	if strings.Contains(got, "http://") || !strings.Contains(got, "firewall") {
		t.Fatalf("advice = %q", got)
	}
}

// A repeated passing preflight report never moves a node back.
func TestPreflightReportNeverRegresses(t *testing.T) {
	pass := NodePreflight{CarrierOK: true, Passed: true}
	for _, s := range []State{StateRestoring, StateRebooting, StateWaiting, StateApplying, StateApplied, StateDone} {
		m := newTestManager(t, NewFakeExecutor())
		m.Start("cl1", []Node{{Hostname: "cube-1", MachineID: "m1"}}, "cube-1", nil, true, "", false, false)
		m.set("cl1", "cube-1", func(nd *NodeDeploy) { nd.State = s })

		m.PreflightReport("cl1", "cube-1", pass)

		d, _ := m.Status("cl1")
		nd := d.Nodes["cube-1"]
		if nd.State != s {
			t.Errorf("passing preflight report moved a %s node back to %s", s, nd.State)
		}
		if nd.InstallerPreflight == nil || !nd.InstallerPreflight.Passed {
			t.Errorf("%s: the report itself was not recorded", s)
		}
		// A failed report cannot pull a node out of a later phase either.
		if s != StateRestoring {
			m.PreflightReport("cl1", "cube-1", NodePreflight{Passed: false})
			if got := m.state("cl1", "cube-1"); got != s {
				t.Errorf("failed preflight report moved a %s node back to %s", s, got)
			}
		}
		m.StopAll()
	}
}

// The agent's loop on hardware: report, green light, report, … until it reads
// its gate. The state the operator sees never steps back.
func TestPreflightRoundsDoNotFlapState(t *testing.T) {
	m := newSettleManager(t)
	m.cfg.GateRecheck = time.Hour
	f := newFakeBMC()
	m.SetGateWriter(f)
	if _, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	waitNode(t, m, "cm", "cc1", "restore gate never confirmed", func(nd *NodeDeploy) bool {
		for _, g := range nd.GateAck {
			if g == int(gateStageRestore) {
				return true
			}
		}
		return false
	})
	var seen []State
	for round := 0; round < 5; round++ {
		m.PreflightReport("cm", "cc1", NodePreflight{CarrierOK: true, Passed: true})
		seen = append(seen, m.state("cm", "cc1"))
		m.GreenLight1("cm", "cc1")
		seen = append(seen, m.state("cm", "cc1"))
	}
	for i := 1; i < len(seen); i++ {
		if stateRank(seen[i]) < stateRank(seen[i-1]) {
			t.Fatalf("state moved back: %v", seen)
		}
	}
	if last := seen[len(seen)-1]; last != StateRestoring {
		t.Fatalf("final state = %s, want restoring (%v)", last, seen)
	}
}

// A fabric that breaks before the node read its gate is still shown.
func TestFailedPreflightReportShowsWhileRestoringIsOnlyClaimed(t *testing.T) {
	m := newTestManager(t, NewFakeExecutor())
	defer m.StopAll()
	m.Start("cl1", []Node{{Hostname: "cube-1", MachineID: "m1"}}, "cube-1", nil, true, "", false, false)
	m.set("cl1", "cube-1", func(nd *NodeDeploy) { nd.State = StateRestoring })
	m.PreflightReport("cl1", "cube-1", NodePreflight{CarrierOK: false, Passed: false})
	d, _ := m.Status("cl1")
	if nd := d.Nodes["cube-1"]; nd.State != StatePreflighting || nd.ErrCode != ErrPFCarrier {
		t.Fatalf("failed preflight hidden behind restoring: %s %s", nd.State, nd.ErrCode)
	}
}

// busyAnchor fails its first reads the way a BMC does while it erases its SEL.
type busyAnchor struct {
	fakeSELObserver
	mu    sync.Mutex
	fails int
	calls int
	id    uint16
}

func (b *busyAnchor) Anchor(context.Context, Node) (uint16, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	if b.calls <= b.fails {
		return 0, errors.New("GetSELInfo failed: cc 0x81 SEL erase in progress")
	}
	return b.id, nil
}

func (b *busyAnchor) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

func anchorManager(t *testing.T, obs SELObserver) (*Manager, *logCapture) {
	t.Helper()
	m := newSettleManager(t)
	m.cfg.AnchorRetryWait = time.Millisecond
	m.cfg.GateRecheck = time.Hour
	m.SetGateWriter(newFakeBMC())
	m.SetSELObserver(obs)
	return m, captureLog(m)
}

// The anchor read waits out the SEL erase: no error line, right anchor.
func TestSELAnchorRetriesWhileEraseInProgress(t *testing.T) {
	obs := &busyAnchor{fails: 2, id: 7}
	m, logs := anchorManager(t, obs)
	d, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Nodes["cc1"].SELAnchor; got != 7 {
		t.Fatalf("anchor = %d, want 7", got)
	}
	if obs.count() != 3 {
		t.Fatalf("anchor reads = %d, want 3", obs.count())
	}
	if l := logs.matching("SEL anchor"); len(l) != 0 {
		t.Fatalf("a healthy BMC logged anchor errors: %v", l)
	}
}

// A BMC that never answers: bounded tries, anchor 0, one log line.
func TestSELAnchorGivesUpWithOneLine(t *testing.T) {
	obs := &busyAnchor{fails: 1 << 30}
	m, logs := anchorManager(t, obs)
	d, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Nodes["cc1"].SELAnchor; got != 0 {
		t.Fatalf("anchor = %d, want the fallback 0", got)
	}
	if obs.count() != m.cfg.AnchorAttempts {
		t.Fatalf("anchor reads = %d, want %d", obs.count(), m.cfg.AnchorAttempts)
	}
	l := logs.matching("SEL anchor")
	if len(l) != 1 || !strings.Contains(l[0], "erase in progress") || !strings.Contains(l[0], "cc1") {
		t.Fatalf("want one plain anchor line, got %v", l)
	}
}

// flakyGate fails WriteGate while fail is set.
type flakyGate struct {
	*fakeBMC
	mu   sync.Mutex
	fail bool
}

func (g *flakyGate) set(fail bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fail = fail
}

func (g *flakyGate) WriteGate(ctx context.Context, n Node, stages ...byte) error {
	g.mu.Lock()
	fail := g.fail
	g.mu.Unlock()
	if fail {
		return errors.New("Get Channel Authentication Capabilities failed: no matching IPMI response")
	}
	return g.fakeBMC.WriteGate(ctx, n, stages...)
}

// A re-check that fails and then passes logs two lines, not one per round.
func TestGateRecheckLogsStreakNotEachRound(t *testing.T) {
	m := newSettleManager(t)
	m.cfg.GateRecheck = time.Hour // rounds are driven by hand below
	g := &flakyGate{fakeBMC: newFakeBMC()}
	m.SetGateWriter(g)
	if _, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	waitGate(t, g.fakeBMC, "cc1", gateStageRestore, "auto mode authorizes restore up front")
	logs := captureLog(m)
	ctx := context.Background()

	m.reconcileGates(ctx, "cm") // healthy round: silent
	if l := logs.matching("gate recheck"); len(l) != 0 {
		t.Fatalf("healthy round logged: %v", l)
	}

	g.set(true)
	for i := 0; i < 5; i++ {
		m.reconcileGates(ctx, "cm")
	}
	l := logs.matching("gate recheck")
	if len(l) != 1 || !strings.Contains(l[0], "cm/cc1") || !strings.Contains(l[0], "busy") || !strings.Contains(l[0], "no matching IPMI response") {
		t.Fatalf("want one line when failures start, got %v", l)
	}

	g.set(false)
	m.reconcileGates(ctx, "cm")
	m.reconcileGates(ctx, "cm")
	l = logs.matching("gate recheck")
	if len(l) != 2 || !strings.Contains(l[1], "after 5 failed round") {
		t.Fatalf("want one recovery line with the count, got %v", l)
	}

	// A failure that stays is said again, with its count.
	g.set(true)
	for i := 0; i < 2*gateFailRelog; i++ {
		m.reconcileGates(ctx, "cm")
	}
	l = logs.matching("gate recheck")
	if len(l) != 5 {
		t.Fatalf("want start + 2 still-failing lines after the first two, got %d: %v", len(l), l)
	}
	if !strings.Contains(l[4], fmt.Sprintf("%d rounds in a row", 2*gateFailRelog)) {
		t.Fatalf("persistent failure line = %q", l[4])
	}
}

// The gate logic is untouched: a failed re-check keeps the confirmed stages.
func TestGateRecheckFailureKeepsAck(t *testing.T) {
	m := newSettleManager(t)
	m.cfg.GateRecheck = time.Hour
	g := &flakyGate{fakeBMC: newFakeBMC()}
	m.SetGateWriter(g)
	if _, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	has := func(nd *NodeDeploy) bool {
		for _, a := range nd.GateAck {
			if a == int(gateStageRestore) {
				return true
			}
		}
		return false
	}
	waitNode(t, m, "cm", "cc1", "restore gate never confirmed", has)
	captureLog(m)
	g.set(true)
	m.reconcileGates(context.Background(), "cm")
	d, _ := m.Status("cm")
	if !has(d.Nodes["cc1"]) {
		t.Fatal("a failed re-check dropped a confirmed gate")
	}
}
