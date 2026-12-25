package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// terminalManager starts one deploy on a fake BMC with gate rounds driven by hand.
func terminalManager(t *testing.T, manual bool, hosts ...string) (*Manager, *fakeBMC) {
	t.Helper()
	m := newSettleManager(t)
	m.cfg.GateRecheck = time.Hour
	f := newFakeBMC()
	m.SetGateWriter(f)
	var nodes []Node
	for i, h := range hosts {
		nodes = append(nodes, Node{Hostname: h, MachineID: string(rune('1' + i))})
	}
	if _, err := m.Start("cm", nodes, hosts[0], nil, manual, "", false, false); err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		waitFor(t, m, "cm", h, StateImaged)
	}
	return m, f
}

var passed = NodePreflight{CarrierOK: true, Passed: true}

func gateWrites(f *fakeBMC, hosts ...string) int {
	n := 0
	for _, h := range hosts {
		n += len(f.callsFor(h))
	}
	return n
}

// wantStopped asserts the node is still the cancelled or failed node it was.
func wantStopped(t *testing.T, m *Manager, host string, code ErrCode, msg, after string) {
	t.Helper()
	d, err := m.Status("cm")
	if err != nil {
		t.Fatal(err)
	}
	nd := d.Nodes[host]
	if nd.State != StateError || nd.ErrCode != code || !strings.HasPrefix(nd.Message, msg) {
		t.Fatalf("after %s: %s = %s/%s %q, want error/%s %q", after, host, nd.State, nd.ErrCode, nd.Message, code, msg)
	}
	if code != ErrApplyFailed && (nd.Light1 == "green" || nd.Light2 == "green") {
		t.Fatalf("after %s: %s shows a green light (%s/%s)", after, host, nd.Light1, nd.Light2)
	}
}

// The hardware case: manual deploy, installer waiting at the preflight gate,
// cancel, and the installer's next passed report.
func TestCancelledManualDeployStaysCancelled(t *testing.T) {
	m, f := terminalManager(t, true, "cc1")
	m.PreflightReport("cm", "cc1", passed)
	waitFor(t, m, "cm", "cc1", StatePreflightOK)
	m.Cancel("cm")
	writes := gateWrites(f, "cc1")

	for round := 0; round < 3; round++ {
		m.PreflightReport("cm", "cc1", passed)
		if m.GreenLight1("cm", "cc1") {
			t.Fatal("green light 1 given to a cancelled node")
		}
	}
	wantStopped(t, m, "cc1", ErrCancelled, "deploy cancelled by operator", "a passed preflight report")
	if m.HasActiveDeploy("cm") {
		t.Fatal("a cancelled deploy counts as active again")
	}
	if m.NodeLive("cm", "cc1") {
		t.Fatal("a cancelled node counts as live")
	}
	if d, _ := m.Status("cm"); d.CanAdvance {
		t.Fatal("a cancelled deploy offers Next")
	}
	if step, err := m.AdvanceStep("cm"); err == nil {
		t.Fatalf("Next accepted on a cancelled deploy (step %d)", step)
	}
	time.Sleep(20 * time.Millisecond) // a wrongly started gate write would land
	if got := gateWrites(f, "cc1"); got != writes {
		t.Fatalf("%d gate write(s) after the cancel", got-writes)
	}
	if f.has("cc1", gateStageRestore) {
		t.Fatal("restore go on the BMC of a cancelled node")
	}
}

// Auto mode writes the gates up front, so a cancel must take them back.
func TestCancelledAutoDeployLosesItsGates(t *testing.T) {
	m, f := terminalManager(t, false, "cc1", "cc2")
	waitGate(t, f, "cc1", gateStageRestore, "auto mode authorizes restore up front")
	waitGate(t, f, "cc2", gateStageRestore, "auto mode authorizes restore up front")
	m.PreflightReport("cm", "cc1", passed)

	m.Cancel("cm")
	deadline := time.Now().Add(3 * time.Second)
	for f.has("cc1", gateStageRestore) || f.has("cc2", gateStageRestore) {
		if time.Now().After(deadline) {
			t.Fatal("restore go still on the BMC after the cancel: the installer would restore")
		}
		time.Sleep(2 * time.Millisecond)
	}
	writes := gateWrites(f, "cc1", "cc2")

	// The installers are still running and keep reporting.
	for _, h := range []string{"cc1", "cc2"} {
		m.PreflightReport("cm", h, passed)
		if m.GreenLight1("cm", h) {
			t.Fatalf("green light 1 given to cancelled node %s", h)
		}
	}
	m.reconcileGates(context.Background(), "cm")
	m.Applied("cm", "cc1") // a master's late report must not release the peers
	time.Sleep(20 * time.Millisecond)
	if got := gateWrites(f, "cc1", "cc2"); got != writes {
		t.Fatalf("%d gate write(s) after the cancel", got-writes)
	}
	for _, h := range []string{"cc1", "cc2"} {
		wantStopped(t, m, h, ErrCancelled, "deploy cancelled by operator", "late reports")
		if f.has(h, gateStageRestore) || f.has(h, gateStageApply) {
			t.Fatalf("gate on the BMC of cancelled node %s", h)
		}
		d, _ := m.Status("cm")
		if nd := d.Nodes[h]; len(nd.Gates) != 0 || len(nd.GateAck) != 0 {
			t.Fatalf("%s keeps authorized gates after the cancel: %v / %v", h, nd.Gates, nd.GateAck)
		}
	}
	if m.HasActiveDeploy("cm") {
		t.Fatal("a cancelled deploy counts as active again")
	}
}

// No report or request from a node changes a cancelled node.
func TestNoNodeReportRevivesCancelledNode(t *testing.T) {
	calls := map[string]func(m *Manager){
		"preflight report, passed": func(m *Manager) { m.PreflightReport("cm", "cc1", passed) },
		"preflight report, failed": func(m *Manager) { m.PreflightReport("cm", "cc1", NodePreflight{}) },
		"preflight progress":       func(m *Manager) { m.PreflightProgress("cm", "cc1") },
		"preflight fail":           func(m *Manager) { m.PreflightFail("cm", "cc1", ErrPFPing, "gave up") },
		"check-in":                 func(m *Manager) { m.CheckIn("cm", "cc1") },
		"green light 1":            func(m *Manager) { m.GreenLight1("cm", "cc1") },
		"restore-done":             func(m *Manager) { m.RestoreDone("cm", "cc1") },
		"apply-started":            func(m *Manager) { m.ApplyStarted("cm", "cc1", true) },
		"wait-master":              func(m *Manager) { m.WaitForMaster("cm", "cc1") },
		"apply-failed":             func(m *Manager) { m.ApplyFailed("cm", "cc1", "boom") },
		"applied":                  func(m *Manager) { m.Applied("cm", "cc1") },
		"report done":              func(m *Manager) { m.Report("cm", "cc1", StateDone, "applied", nil) },
		"SEL restoring":            func(m *Manager) { m.MergeSEL("cm", "cc1", SELStatus{Phase: "restoring", Result: "ok"}) },
		"SEL done":                 func(m *Manager) { m.MergeSEL("cm", "cc1", SELStatus{Phase: "done", Result: "ok"}) },
		"SEL error":                func(m *Manager) { m.MergeSEL("cm", "cc1", SELStatus{Phase: "applying", Result: "error", Detail: "x"}) },
		"re-kick":                  func(m *Manager) { _ = m.RekickPreflight("cm", "cc1") },
		"release":                  func(m *Manager) { _ = m.ReleaseNode("cm", "cc1") },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			m, f := terminalManager(t, true, "cc1")
			m.PreflightReport("cm", "cc1", passed)
			m.Cancel("cm")
			writes := gateWrites(f, "cc1")
			call(m)
			wantStopped(t, m, "cc1", ErrCancelled, "deploy cancelled by operator", name)
			if m.HasActiveDeploy("cm") || m.ApplyProceed("cm", "cc1") {
				t.Fatalf("%s made the cancelled deploy live again", name)
			}
			time.Sleep(10 * time.Millisecond)
			if got := gateWrites(f, "cc1"); got != writes {
				t.Fatalf("%s wrote a gate for a cancelled node", name)
			}
		})
	}
}

// A node that failed by itself is final too, while its peers carry on.
func TestFailedNodeNotRevivedByLateReport(t *testing.T) {
	m, f := terminalManager(t, false, "cc1", "cc2")
	waitGate(t, f, "cc2", gateStageRestore, "auto mode authorizes restore up front")
	m.set("cm", "cc2", func(nd *NodeDeploy) {
		nd.State, nd.ErrCode, nd.Message = StateError, ErrPXETimeout, "timed out waiting for install"
	})
	m.PreflightProgress("cm", "cc2")
	m.PreflightReport("cm", "cc2", passed)
	m.CheckIn("cm", "cc2")
	wantStopped(t, m, "cc2", ErrPXETimeout, "timed out waiting for install", "a late report")
	if m.NodeLive("cm", "cc2") {
		t.Fatal("a failed node counts as live")
	}
	if !m.NodeLive("cm", "cc1") || !m.HasActiveDeploy("cm") {
		t.Fatal("the other node's run was stopped by its peer's failure")
	}
	// The peer's own preflight still records, but no green light with a failed node.
	m.PreflightReport("cm", "cc1", passed)
	if m.GreenLight1("cm", "cc1") {
		t.Fatal("green light 1 with a failed node in the deploy")
	}

	m.set("cm", "cc1", func(nd *NodeDeploy) { nd.State = StateApplying })
	m.ApplyFailed("cm", "cc1", "snapshot_apply failed")
	m.Report("cm", "cc1", StateDone, "applied", nil)
	m.MergeSEL("cm", "cc1", SELStatus{Phase: "done", Result: "ok"})
	wantStopped(t, m, "cc1", ErrApplyFailed, "snapshot_apply failed", "a late done report")
}

// A new Start is the only way on, and it runs as usual.
func TestStartAfterCancelRunsNormally(t *testing.T) {
	m, f := terminalManager(t, false, "cc1")
	m.PreflightReport("cm", "cc1", passed)
	m.Cancel("cm")
	if _, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, m, "cm", "cc1", StateImaged)
	waitGate(t, f, "cc1", gateStageRestore, "the new run authorizes restore")
	if !m.NodeLive("cm", "cc1") || !m.HasActiveDeploy("cm") {
		t.Fatal("the new run is not live")
	}
	m.PreflightReport("cm", "cc1", passed)
	waitFor(t, m, "cm", "cc1", StatePreflightOK)
	waitNode(t, m, "cm", "cc1", "restore gate never confirmed", func(nd *NodeDeploy) bool { return len(nd.GateAck) > 0 })
	if !m.GreenLight1("cm", "cc1") {
		t.Fatal("no green light 1 in the new run")
	}
	waitFor(t, m, "cm", "cc1", StateRestoring)
}

// After a restart the interrupted nodes stay failed whatever still reports.
func TestInterruptedNodeNotRevivedByLateReport(t *testing.T) {
	old := newTestManager(t, NewFakeExecutor())
	if err := old.store.Save(&Deploy{ClusterID: "cm", Master: "cc1", Manual: true, ManualStep: StepPreflight, Nodes: map[string]*NodeDeploy{
		"cc1": {Hostname: "cc1", State: StatePreflightOK, InstallerPreflight: &NodePreflight{CarrierOK: true, Passed: true}},
	}}); err != nil {
		t.Fatal(err)
	}
	m := NewManager(old.store, NewFakeExecutor(), Config{})
	f := newFakeBMC()
	m.SetGateWriter(f)
	m.RecoverInterrupted()

	m.PreflightReport("cm", "cc1", passed)
	m.PreflightProgress("cm", "cc1")
	m.Report("cm", "cc1", StateDone, "applied", nil)
	if m.GreenLight1("cm", "cc1") {
		t.Fatal("green light 1 after a driver restart")
	}
	if _, err := m.AdvanceStep("cm"); err == nil {
		t.Fatal("Next accepted after a driver restart")
	}
	wantStopped(t, m, "cc1", ErrInterrupted, "interrupted by a driver restart", "late reports")
	if m.HasActiveDeploy("cm") || m.NodeLive("cm", "cc1") {
		t.Fatal("an interrupted deploy counts as live")
	}
	if d, _ := m.Status("cm"); d.CanAdvance {
		t.Fatal("an interrupted deploy offers Next")
	}
	if gateWrites(f, "cc1") != 0 {
		t.Fatal("gate written after a driver restart")
	}
}

// A cancel followed at once by a new deploy: the old run's gate removal must
// not take the new run's gates.
func TestCancelThenStartKeepsNewRunGates(t *testing.T) {
	m, f := terminalManager(t, false, "cc1")
	waitGate(t, f, "cc1", gateStageRestore, "auto mode authorizes restore up front")
	for round := 0; round < 5; round++ {
		m.Cancel("cm")
		if _, err := m.Start("cm", []Node{{Hostname: "cc1", MachineID: "1"}}, "cc1", nil, false, "", false, false); err != nil {
			t.Fatal(err)
		}
		waitGate(t, f, "cc1", gateStageRestore, "the new run authorizes restore")
		time.Sleep(15 * time.Millisecond) // a late removal from the old run would land
		if !f.has("cc1", gateStageRestore) {
			t.Fatalf("round %d: the cancelled run's gate removal wiped the new run's restore go", round)
		}
	}
}

// restartedManager saves a run as an old driver left it, with every node's go
// records on its BMC, and starts a new manager on the same store.
func restartedManager(t *testing.T, states map[string]State) (*Manager, *fakeBMC, []Node) {
	t.Helper()
	old := newTestManager(t, NewFakeExecutor())
	d := &Deploy{ClusterID: "cr", Master: "n1", Nodes: map[string]*NodeDeploy{}}
	f := newFakeBMC()
	var nodes []Node
	for h, s := range states {
		d.Nodes[h] = &NodeDeploy{Hostname: h, MachineID: "m-" + h, State: s,
			Gates: []int{int(gateStageRestore), int(gateStageReboot)}, GateAck: []int{int(gateStageRestore), int(gateStageReboot)}}
		n := Node{Hostname: h, MachineID: "m-" + h}
		nodes = append(nodes, n)
		if err := f.WriteGate(context.Background(), n, gateStageRestore, gateStageReboot); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.store.Save(d); err != nil {
		t.Fatal(err)
	}
	m := NewManager(old.store, NewFakeExecutor(), Config{PollInterval: time.Millisecond, BootResetVerify: time.Millisecond})
	m.SetGateWriter(f)
	t.Cleanup(m.StopAll)
	m.RecoverInterrupted()
	return m, f, nodes
}

func restartedNode(t *testing.T, m *Manager, host string) *NodeDeploy {
	t.Helper()
	d, err := m.Status("cr")
	if err != nil {
		t.Fatal(err)
	}
	return d.Nodes[host]
}

// After a restart the go records of a node that had not begun to restore are
// taken back; a node that was already installing is left alone and says so.
func TestRestartRevokesGatesOfNodesNotYetRestoring(t *testing.T) {
	m, f, nodes := restartedManager(t, map[string]State{
		"n1": StatePreflightOK, "n2": StateRestoring, "n3": StateNetbooting, "n4": StateApplying, "n5": StateDone,
	})
	m.RevokeGatesAfterRestart("cr", nodes)

	waitUntil(t, func() bool { return !f.has("n1", gateStageRestore) && !f.has("n3", gateStageRestore) })
	time.Sleep(30 * time.Millisecond)
	for _, h := range []string{"n2", "n4", "n5"} {
		if f.cleared(h) != 0 || !f.has(h, gateStageRestore) {
			t.Fatalf("%s was already installing or done; its BMC must not be touched (clears=%d)", h, f.cleared(h))
		}
	}
	for _, h := range []string{"n1", "n3"} {
		nd := restartedNode(t, m, h)
		if len(nd.Gates) != 0 || len(nd.GateAck) != 0 {
			t.Fatalf("%s keeps its gate ledger: %v", h, nd.Gates)
		}
		// n1 had passed preflight with its go on the BMC: it may have gone on.
		want := interruptedMsg
		if h == "n1" {
			want += restorePossibleNote
		}
		if nd.ErrCode != ErrInterrupted || nd.Message != want {
			t.Fatalf("%s = %s %q", h, nd.ErrCode, nd.Message)
		}
	}
	for _, h := range []string{"n2", "n4"} {
		if nd := restartedNode(t, m, h); nd.ErrCode != ErrInterrupted || !strings.Contains(nd.Message, "was already installing when the driver restarted") {
			t.Fatalf("%s does not say it was already installing: %q", h, nd.Message)
		}
	}
	if nd := restartedNode(t, m, "n5"); nd.State != StateDone || nd.Message != "" {
		t.Fatalf("done node changed: %+v", nd)
	}
	// Once only.
	m.RevokeGatesAfterRestart("cr", nodes)
	time.Sleep(30 * time.Millisecond)
	if f.cleared("n1") != 1 {
		t.Fatalf("second call cleared again: %d", f.cleared("n1"))
	}
}

// No BMC details, or a BMC that does not confirm: the node says so.
func TestRestartRevokeUnconfirmedIsToldOnTheNode(t *testing.T) {
	m, f, nodes := restartedManager(t, map[string]State{"n1": StatePreflightOK, "n2": StatePreflighting})
	f.mu.Lock()
	f.clearErr = errors.New("no matching IPMI response")
	f.mu.Unlock()
	var withDetails []Node
	for _, n := range nodes {
		if n.Hostname == "n1" {
			withDetails = append(withDetails, n)
		}
	}
	m.RevokeGatesAfterRestart("cr", withDetails) // n2: no BMC details

	for _, h := range []string{"n1", "n2"} {
		waitUntil(t, func() bool {
			return strings.Contains(restartedNode(t, m, h).Message, "go records could not be removed")
		})
		if msg := restartedNode(t, m, h).Message; !strings.Contains(msg, "power the server off") || !strings.HasPrefix(msg, interruptedMsg) {
			t.Fatalf("%s message = %q", h, msg)
		}
	}
	if f.cleared("n1") != 2 || f.cleared("n2") != 0 {
		t.Fatalf("clears: n1=%d (want 2 tries) n2=%d (want 0)", f.cleared("n1"), f.cleared("n2"))
	}
}

// A newer run of the cluster, or another cluster's run on the same server,
// owns the BMC: nothing is removed.
func TestRestartRevokeLeavesOwnedServersAlone(t *testing.T) {
	m, f, nodes := restartedManager(t, map[string]State{"n1": StatePreflightOK})
	if _, err := m.Start("cr", nodes, "n1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	waitGate(t, f, "n1", gateStageRestore, "the new run authorizes restore")
	clears := f.cleared("n1") // the new run's own clear at start
	m.RevokeGatesAfterRestart("cr", nodes)
	time.Sleep(30 * time.Millisecond)
	if f.cleared("n1") != clears || !f.has("n1", gateStageRestore) {
		t.Fatal("the restart clean-up wiped a newer run's go records")
	}
	m.Cancel("cr")

	m2, f2, nodes2 := restartedManager(t, map[string]State{"n1": StatePreflightOK})
	if _, err := m2.Start("other", []Node{{Hostname: "x1", MachineID: "m-n1"}}, "x1", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	defer m2.Cancel("other")
	m2.RevokeGatesAfterRestart("cr", nodes2)
	time.Sleep(30 * time.Millisecond)
	if f2.cleared("n1") != 0 {
		t.Fatal("the restart clean-up cleared a server another cluster's deploy owns")
	}
	if msg := restartedNode(t, m2, "n1").Message; msg != interruptedMsg+restorePossibleNote {
		t.Fatalf("superseded clean-up changed the node message: %q", msg)
	}
}
