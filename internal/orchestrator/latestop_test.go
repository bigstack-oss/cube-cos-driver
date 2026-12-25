package orchestrator

import (
	"strings"
	"testing"
	"time"
)

func cellsOf(nd *NodeDeploy) string {
	var out []string
	for _, c := range nd.Progress {
		out = append(out, c.Name+"="+string(c.Status))
	}
	return strings.Join(out, " ")
}

// restoringManager starts an automatic one-master deploy and brings the given
// hosts to restoring through the green light.
func restoringManager(t *testing.T, hosts ...string) (*Manager, *fakeBMC) {
	t.Helper()
	m, f := terminalManager(t, false, hosts...)
	for _, h := range hosts {
		m.PreflightReport("cm", h, passed)
		waitNode(t, m, "cm", h, "restore gate never confirmed", func(nd *NodeDeploy) bool { return len(nd.GateAck) > 0 })
	}
	for _, h := range hosts {
		if !m.GreenLight1("cm", h) {
			t.Fatalf("no green light 1 for %s", h)
		}
		waitFor(t, m, "cm", h, StateRestoring)
	}
	return m, f
}

// wantFinal asserts what PR #192 guarantees for a stopped node: it is not
// live, gets no green light, no apply go and no gate write.
func wantFinal(t *testing.T, m *Manager, f *fakeBMC, host string, call func()) {
	t.Helper()
	writes := gateWrites(f, host)
	call()
	time.Sleep(20 * time.Millisecond)
	if nd := status(t, m).Nodes[host]; nd.State != StateError {
		t.Fatalf("%s left error: %s", host, nd.State)
	}
	if m.NodeLive("cm", host) || m.GreenLight1("cm", host) || m.ApplyProceed("cm", host) || m.HasActiveDeploy("cm") {
		t.Fatalf("%s counts as live again", host)
	}
	if got := gateWrites(f, host); got != writes {
		t.Fatalf("%d gate write(s) for stopped node %s", got-writes, host)
	}
}

// The hardware case: the cancel arrives when the node already shows restoring.
func TestCancelAtRestoringSaysNotStopped(t *testing.T) {
	reports := map[string]func(m *Manager){
		"in-band restore-done": func(m *Manager) { m.RestoreDone("cm", "cc1") },
		"SEL restore-done":     func(m *Manager) { m.MergeSEL("cm", "cc1", SELStatus{Phase: "restore-done", Result: "ok"}) },
	}
	for name, restoreDone := range reports {
		t.Run(name, func(t *testing.T) {
			m, f := restoringManager(t, "cc1")
			logs := captureLog(m)
			m.Cancel("cm")

			d := status(t, m)
			nd := d.Nodes["cc1"]
			if nd.State != StateError || nd.ErrCode != ErrCancelledTooLate {
				t.Fatalf("cc1 = %s/%s, want error/%s", nd.State, nd.ErrCode, ErrCancelledTooLate)
			}
			if nd.Message != cancelledMsg+restoreRunningNote {
				t.Fatalf("message = %q", nd.Message)
			}
			for _, want := range []string{"restore had already started", "disks are being overwritten", "cannot be stopped from the driver", "treat the server as wiped"} {
				if !strings.Contains(nd.Message, want) {
					t.Fatalf("message lacks %q: %q", want, nd.Message)
				}
			}
			if nd.StoppedIn != StateRestoring || nd.RestoreAfterStop != RestoreRunning {
				t.Fatalf("stoppedIn=%q restoreAfterStop=%q", nd.StoppedIn, nd.RestoreAfterStop)
			}
			if got := cellsOf(nd); got != "preflight=done restore=active reboot=pending apply=pending set-ready=pending" {
				t.Fatalf("progress = %s", got)
			}
			if d.Status != DeployCancelled || d.StatusReason != "cancelled by the operator — restore not stopped, still running on cc1" {
				t.Fatalf("status = %q %q", d.Status, d.StatusReason)
			}
			if l := logs.matching("cancelled by operator: 0 node(s) stopped, 1 already restoring or later (not stopped), 0 with the go to restore"); len(l) != 1 {
				t.Fatalf("cancel log line: %v", logs.matching("cancelled by operator"))
			}
			// Still final, and its go records are still taken back.
			if len(nd.Gates) != 0 || len(nd.GateAck) != 0 {
				t.Fatalf("gate ledger kept: %v", nd.Gates)
			}
			waitUntil(t, func() bool { return !f.has("cc1", gateStageRestore) && !f.has("cc1", gateStageReboot) })

			wantFinal(t, m, f, "cc1", func() { restoreDone(m); restoreDone(m) })
			d = status(t, m)
			nd = d.Nodes["cc1"]
			if nd.ErrCode != ErrCancelledTooLate || nd.RestoreAfterStop != RestoreFinished || nd.StoppedIn != StateRestoring {
				t.Fatalf("after restore-done: %s restoreAfterStop=%q stoppedIn=%q", nd.ErrCode, nd.RestoreAfterStop, nd.StoppedIn)
			}
			if nd.Message != cancelledMsg+restoreRunningNote+restoreEndedNote+installerWaitsNote {
				t.Fatalf("message after restore-done = %q", nd.Message)
			}
			if !strings.Contains(nd.Message, "installer is now waiting and will not boot the new system") {
				t.Fatalf("message = %q", nd.Message)
			}
			if got := cellsOf(nd); got != "preflight=done restore=done reboot=pending apply=pending set-ready=pending" {
				t.Fatalf("progress after restore-done = %s", got)
			}
			if d.Status != DeployCancelled || d.StatusReason != "cancelled by the operator — disks already overwritten on cc1" {
				t.Fatalf("status after restore-done = %q %q", d.Status, d.StatusReason)
			}
			if l := logs.matching("cc1 finished its restore after it was stopped"); len(l) != 1 {
				t.Fatalf("restore-done log lines: %v", l)
			}
		})
	}
}

// One node restoring, one with its go but not seen restoring, one in preflight.
func TestCancelCountsStoppedAndNotStopped(t *testing.T) {
	m, f := terminalManager(t, false, "a", "b", "c")
	logs := captureLog(m)
	for _, h := range []string{"a", "b", "c"} {
		waitGate(t, f, h, gateStageRestore, "auto mode authorizes restore up front")
	}
	m.PreflightReport("cm", "a", passed)
	m.MergeSEL("cm", "a", SELStatus{Phase: "restoring", Result: "ok"})
	m.PreflightReport("cm", "b", passed)
	m.PreflightProgress("cm", "c")
	m.Cancel("cm")

	d := status(t, m)
	want := map[string]struct {
		code  ErrCode
		msg   string
		after RestoreAfterStop
		cells string
	}{
		"a": {ErrCancelledTooLate, cancelledMsg + restoreRunningNote, RestoreRunning, "preflight=done restore=active reboot=pending apply=pending set-ready=pending"},
		"b": {ErrCancelled, cancelledMsg + restorePossibleNote, RestorePossible, "preflight=error restore=pending reboot=pending apply=pending"},
		"c": {ErrCancelled, cancelledMsg, "", "preflight=error restore=pending reboot=pending apply=pending"},
	}
	for h, w := range want {
		nd := d.Nodes[h]
		if nd.State != StateError || nd.ErrCode != w.code || nd.Message != w.msg || nd.RestoreAfterStop != w.after || cellsOf(nd) != w.cells {
			t.Errorf("%s = %s/%s %q restoreAfterStop=%q cells=%s", h, nd.State, nd.ErrCode, nd.Message, nd.RestoreAfterStop, cellsOf(nd))
		}
	}
	if !strings.Contains(d.Nodes["b"].Message, "may not have been stopped — check its console") {
		t.Errorf("b message = %q", d.Nodes["b"].Message)
	}
	if d.StatusReason != "cancelled by the operator — restore not stopped, still running on a; may not have been stopped: b" {
		t.Errorf("reason = %q", d.StatusReason)
	}
	if l := logs.matching("1 node(s) stopped, 1 already restoring or later (not stopped), 1 with the go to restore (may not be stopped)"); len(l) != 1 {
		t.Errorf("cancel log: %v", logs.matching("cancelled by operator"))
	}
	// The master's late reports release no peer.
	for _, h := range []string{"a", "b", "c"} {
		wantFinal(t, m, f, h, func() { m.RestoreDone("cm", "a"); m.Applied("cm", "a") })
	}

	// b's installer had read its go after all.
	m.RestoreDone("cm", "b")
	d = status(t, m)
	nb := d.Nodes["b"]
	if nb.State != StateError || nb.ErrCode != ErrCancelledTooLate || nb.RestoreAfterStop != RestoreFinished ||
		nb.Message != cancelledMsg+restorePossibleNote+restoreRanNote+installerWaitsNote {
		t.Errorf("b after restore-done = %s/%s %q", nb.State, nb.ErrCode, nb.Message)
	}
	if got := cellsOf(nb); got != "preflight=done restore=done reboot=pending apply=pending" {
		t.Errorf("b progress = %s", got)
	}
	// c never had a restore to finish: a stray report changes nothing.
	m.RestoreDone("cm", "c")
	if nc := status(t, m).Nodes["c"]; nc.ErrCode != ErrCancelled || nc.Message != cancelledMsg || nc.RestoreAfterStop != "" {
		t.Errorf("c after a stray restore-done = %s %q", nc.ErrCode, nc.Message)
	}
	if d.StatusReason != "cancelled by the operator — disks already overwritten on a, b" {
		t.Errorf("reason after restore-done = %q", d.StatusReason)
	}
}

// A manual deploy holds the restore go until Next: a cancel at preflight-ok
// stops the node, as before.
func TestCancelBeforeTheGoIsUnchanged(t *testing.T) {
	m, _ := terminalManager(t, true, "cc1")
	m.PreflightReport("cm", "cc1", passed)
	waitFor(t, m, "cm", "cc1", StatePreflightOK)
	m.Cancel("cm")
	d := status(t, m)
	nd := d.Nodes["cc1"]
	if nd.ErrCode != ErrCancelled || nd.Message != cancelledMsg || nd.RestoreAfterStop != "" || nd.StoppedIn != StatePreflightOK {
		t.Fatalf("cc1 = %s %q restoreAfterStop=%q stoppedIn=%q", nd.ErrCode, nd.Message, nd.RestoreAfterStop, nd.StoppedIn)
	}
	if got := cellsOf(nd); !strings.HasPrefix(got, "preflight=error restore=pending") {
		t.Fatalf("progress = %s", got)
	}
	if d.StatusReason != "cancelled by the operator" {
		t.Fatalf("reason = %q", d.StatusReason)
	}
}

// Past the restore the disks are already overwritten.
func TestCancelAfterRestoreSaysOverwritten(t *testing.T) {
	for _, s := range []State{StateRebooting, StateWaiting, StateApplying} {
		t.Run(string(s), func(t *testing.T) {
			m, _ := restoringManager(t, "cc1")
			m.Report("cm", "cc1", s, "", nil)
			m.Cancel("cm")
			nd := status(t, m).Nodes["cc1"]
			if nd.ErrCode != ErrCancelledTooLate || nd.Message != cancelledMsg+restoreFinishedNote ||
				nd.RestoreAfterStop != RestoreFinished || nd.StoppedIn != s {
				t.Fatalf("cc1 = %s %q restoreAfterStop=%q stoppedIn=%q", nd.ErrCode, nd.Message, nd.RestoreAfterStop, nd.StoppedIn)
			}
			if nd.Progress[0].Status != CellDone || nd.Progress[1].Status != CellDone {
				t.Fatalf("progress = %s", cellsOf(nd))
			}
		})
	}
}

// A peer the driver fails while it restores keeps the fact, and its go
// records as before.
func TestMasterFailureKeepsRestoringPeerFact(t *testing.T) {
	m, f := restoringManager(t, "a", "b")
	m.Report("cm", "a", StateApplying, "", nil)
	m.ApplyFailed("cm", "a", "boom")

	d := status(t, m)
	nd := d.Nodes["b"]
	if nd.State != StateError || nd.ErrCode != ErrMasterFailed || nd.StoppedIn != StateRestoring || nd.RestoreAfterStop != RestoreRunning {
		t.Fatalf("b = %s/%s stoppedIn=%q restoreAfterStop=%q", nd.State, nd.ErrCode, nd.StoppedIn, nd.RestoreAfterStop)
	}
	if !strings.HasPrefix(nd.Message, "master a failed (APPLY_FAILED)") || !strings.HasSuffix(nd.Message, restoreRunningNote) {
		t.Fatalf("b message = %q", nd.Message)
	}
	if got := cellsOf(nd); got != "preflight=done restore=active reboot=pending apply=pending" {
		t.Fatalf("b progress = %s", got)
	}
	if !strings.Contains(d.StatusReason, "master a failed (APPLY_FAILED)") || !strings.HasSuffix(d.StatusReason, " — restore not stopped, still running on b") {
		t.Fatalf("reason = %q", d.StatusReason)
	}
	if len(nd.Gates) == 0 || !f.has("b", gateStageRestore) {
		t.Fatal("a peer failed while restoring lost its go records")
	}
	m.RestoreDone("cm", "b")
	nd = status(t, m).Nodes["b"]
	if nd.State != StateError || nd.RestoreAfterStop != RestoreFinished || !strings.HasSuffix(nd.Message, restoreEndedNote+installerGoesNote) {
		t.Fatalf("b after restore-done = %s %q", nd.State, nd.Message)
	}
	if got := cellsOf(nd); got != "preflight=done restore=done reboot=pending apply=pending" {
		t.Fatalf("b progress after restore-done = %s", got)
	}
	if err := m.ReleaseNode("cm", "b"); err == nil {
		t.Fatal("release accepted for a failed peer")
	}
}

// A restore that ran out of time keeps its red cell and says the disks are
// being overwritten.
func TestRestoreTimeoutSaysNotStopped(t *testing.T) {
	lim := 150 * time.Millisecond
	m, _ := limitManager(t, Config{PreflightTimeout: time.Hour, RestoreTimeout: lim, RebootTimeout: time.Hour, ApplyTimeout: time.Hour}, false, "a", "a")
	m.Report("cm", "a", StateRestoring, "", nil)
	nd := waitNode(t, m, "cm", "a", "restore limit", func(nd *NodeDeploy) bool { return nd.State == StateError })
	if nd.ErrCode != ErrRestoreTimeout || nd.RestoreAfterStop != RestoreRunning || nd.StoppedIn != StateRestoring {
		t.Fatalf("a = %s restoreAfterStop=%q stoppedIn=%q", nd.ErrCode, nd.RestoreAfterStop, nd.StoppedIn)
	}
	if !strings.HasPrefix(nd.Message, "no progress in restore") || !strings.HasSuffix(nd.Message, "deploy the cluster again"+restoreRunningNote) {
		t.Fatalf("message = %q", nd.Message)
	}
	if got := cellsOf(nd); !strings.HasPrefix(got, "preflight=done restore=error") {
		t.Fatalf("progress = %s", got)
	}
	m.MergeSEL("cm", "a", SELStatus{Phase: "restore-done", Result: "ok"})
	nd = status(t, m).Nodes["a"]
	if nd.State != StateError || nd.ErrCode != ErrRestoreTimeout || !strings.HasPrefix(cellsOf(nd), "preflight=done restore=done") {
		t.Fatalf("after restore-done: %s/%s %s", nd.State, nd.ErrCode, cellsOf(nd))
	}
}

// The SEL poll keeps reading a stopped node while its restore may be running.
func TestRestoreOpenOnlyWhileRestoreMayRun(t *testing.T) {
	m, _ := restoringManager(t, "a", "b")
	if m.restoreOpen("cm", "a") {
		t.Fatal("a live node counts as a stopped restore")
	}
	m.Cancel("cm")
	if !m.restoreOpen("cm", "a") || !m.restoreOpen("cm", "b") {
		t.Fatal("a node cancelled while restoring is not watched")
	}
	m.RestoreDone("cm", "a")
	if m.restoreOpen("cm", "a") || !m.restoreOpen("cm", "b") {
		t.Fatal("restoreOpen after a's restore-done")
	}
}

// A driver restart records the same fact, and a restore-done that arrives
// afterwards lands on the saved record.
func TestRestartKeepsRestoringFact(t *testing.T) {
	m, _, _ := restartedManager(t, map[string]State{"n1": StateNetbooting, "n2": StateRestoring, "n3": StateWaiting})
	n2 := restartedNode(t, m, "n2")
	if n2.ErrCode != ErrInterrupted || n2.StoppedIn != StateRestoring || n2.RestoreAfterStop != RestoreRunning ||
		n2.Message != interruptedMsg+alreadyInstallingNote+restoreRunningNote {
		t.Fatalf("n2 = %s stoppedIn=%q restoreAfterStop=%q %q", n2.ErrCode, n2.StoppedIn, n2.RestoreAfterStop, n2.Message)
	}
	if got := cellsOf(n2); got != "preflight=done restore=active reboot=pending apply=pending" {
		t.Fatalf("n2 progress = %s", got)
	}
	if n3 := restartedNode(t, m, "n3"); n3.RestoreAfterStop != RestoreFinished || !strings.HasSuffix(n3.Message, restoreFinishedNote) {
		t.Fatalf("n3 = %q %q", n3.RestoreAfterStop, n3.Message)
	}
	if n1 := restartedNode(t, m, "n1"); n1.RestoreAfterStop != "" || n1.Message != interruptedMsg || n1.StoppedIn != StateNetbooting {
		t.Fatalf("n1 = %q %q", n1.RestoreAfterStop, n1.Message)
	}

	m.RestoreDone("cr", "n2")
	n2 = restartedNode(t, m, "n2")
	if n2.State != StateError || n2.ErrCode != ErrInterrupted || n2.RestoreAfterStop != RestoreFinished ||
		!strings.HasSuffix(n2.Message, restoreEndedNote+installerGoesNote) {
		t.Fatalf("n2 after restore-done = %s/%s %q", n2.State, n2.ErrCode, n2.Message)
	}
	if got := cellsOf(n2); got != "preflight=done restore=done reboot=pending apply=pending" {
		t.Fatalf("n2 progress after restore-done = %s", got)
	}
	if m.HasActiveDeploy("cr") || m.NodeLive("cr", "n2") {
		t.Fatal("a restore-done made an interrupted deploy live")
	}
}
