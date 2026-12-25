package orchestrator

import (
	"strings"
	"testing"
	"time"
)

// limitManager starts one deploy with short step limits on a fake BMC.
func limitManager(t *testing.T, cfg Config, manual bool, master string, hosts ...string) (*Manager, *fakeBMC) {
	t.Helper()
	m := newSettleManager(t)
	m.cfg.GateRecheck = time.Hour
	m.cfg.PreflightTimeout, m.cfg.RestoreTimeout = cfg.PreflightTimeout, cfg.RestoreTimeout
	m.cfg.RebootTimeout, m.cfg.ApplyTimeout = cfg.RebootTimeout, cfg.ApplyTimeout
	m.cfg = m.cfg.withDefaults()
	f := newFakeBMC()
	m.SetGateWriter(f)
	var nodes []Node
	for i, h := range hosts {
		nodes = append(nodes, Node{Hostname: h, MachineID: string(rune('1' + i))})
	}
	if _, err := m.Start("cm", nodes, master, nil, manual, "", false, false); err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		waitFor(t, m, "cm", h, StateImaged)
	}
	return m, f
}

func status(t *testing.T, m *Manager) *Deploy {
	t.Helper()
	d, err := m.Status("cm")
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStepLimitDefaults(t *testing.T) {
	c := Config{}.withDefaults()
	if c.PreflightTimeout != 30*time.Minute || c.RestoreTimeout != 90*time.Minute ||
		c.RebootTimeout != 30*time.Minute || c.ApplyTimeout != 2*time.Hour {
		t.Fatalf("step limits = %s/%s/%s/%s", c.PreflightTimeout, c.RestoreTimeout, c.RebootTimeout, c.ApplyTimeout)
	}
}

func TestDeployStatusRunningThenDone(t *testing.T) {
	m, _ := limitManager(t, Config{}, false, "a", "a", "b")
	if d := status(t, m); d.Status != DeployRunning || d.StatusReason != "" {
		t.Fatalf("status = %q %q, want running", d.Status, d.StatusReason)
	}
	m.Applied("cm", "a")
	m.Applied("cm", "b")
	if d := status(t, m); d.Status != DeployDone {
		t.Fatalf("status = %q, want done", d.Status)
	}
}

func TestDeployStatusCancelled(t *testing.T) {
	m, _ := limitManager(t, Config{}, false, "a", "a", "b")
	m.Cancel("cm")
	if d := status(t, m); d.Status != DeployCancelled {
		t.Fatalf("status = %q, want cancelled", d.Status)
	}
}

// The master fails: the deploy is failed and the peers are failed with a
// reason that names the master. A peer that had not begun to restore loses its
// go records; one already past restore keeps them and gets no apply go.
func TestMasterFailureFailsPeers(t *testing.T) {
	m, f := limitManager(t, Config{}, false, "a", "a", "b", "c")
	waitGate(t, f, "b", gateStageRestore, "deploy start")
	waitGate(t, f, "c", gateStageRestore, "deploy start")
	m.PreflightProgress("cm", "b") // b: still in preflight
	m.PreflightProgress("cm", "c")
	m.Report("cm", "c", StateRebooting, "", nil)
	m.WaitForMaster("cm", "c") // c: installed, waiting for the master
	m.Report("cm", "a", StateApplying, "", nil)
	m.ApplyFailed("cm", "a", "boom")

	d := status(t, m)
	if d.Status != DeployFailed || !strings.Contains(d.StatusReason, "master a failed (APPLY_FAILED)") {
		t.Fatalf("status = %q %q", d.Status, d.StatusReason)
	}
	for _, h := range []string{"b", "c"} {
		nd := d.Nodes[h]
		if nd.State != StateError || nd.ErrCode != ErrMasterFailed || !strings.Contains(nd.Message, "master a failed") {
			t.Fatalf("%s = %s/%s %q", h, nd.State, nd.ErrCode, nd.Message)
		}
	}
	if len(d.Nodes["b"].Gates) != 0 {
		t.Fatalf("b keeps gates %v after the master failed before its restore", d.Nodes["b"].Gates)
	}
	waitUntil(t, func() bool { return f.cleared("b") >= 2 }) // start + revoke
	if cells := d.Nodes["c"].Progress; cells[3].Status != CellError || cells[0].Status != CellDone {
		t.Fatalf("c progress = %+v, want apply red after a green preflight", cells)
	}
	if d.Nodes["b"].Progress[0].Status != CellError {
		t.Fatalf("b progress = %+v, want preflight red", d.Nodes["b"].Progress)
	}
	// Failed is final: no green light, no release, no gate.
	m.PreflightReport("cm", "b", passed)
	if m.GreenLight1("cm", "b") {
		t.Fatal("green light for a peer of a failed master")
	}
	if err := m.ReleaseNode("cm", "c"); err == nil {
		t.Fatal("release accepted for a peer of a failed master")
	}
}

// A master that fails on its BMC fails the peers too.
func TestMasterBMCFailureFailsPeers(t *testing.T) {
	exec := NewFakeExecutor()
	exec.FailPreflight["a"] = true
	m := newTestManager(t, exec)
	defer m.StopAll()
	m.Start("cm", []Node{{Hostname: "a", MachineID: "1"}, {Hostname: "b", MachineID: "2"}}, "a", nil, false, "", false, false)
	waitFor(t, m, "cm", "b", StateError)
	if nd := status(t, m).Nodes["b"]; nd.ErrCode != ErrMasterFailed {
		t.Fatalf("b = %s, want MASTER_FAILED", nd.ErrCode)
	}
}

func TestStepLimits(t *testing.T) {
	lim := 150 * time.Millisecond
	cfg := Config{PreflightTimeout: lim, RestoreTimeout: lim, RebootTimeout: lim, ApplyTimeout: lim}
	m, _ := limitManager(t, cfg, false, "m", "m", "pf", "rs", "rb", "ap")
	m.PreflightProgress("cm", "pf")
	m.Report("cm", "rs", StateRestoring, "", nil)
	m.Report("cm", "rb", StateRebooting, "", nil)
	m.Report("cm", "ap", StateApplying, "", nil)
	m.Applied("cm", "m")
	want := map[string]ErrCode{"pf": ErrPFTimeout, "rs": ErrRestoreTimeout, "rb": ErrRebootTimeout, "ap": ErrApplyTimeout}
	for h, code := range want {
		nd := waitNode(t, m, "cm", h, "step limit", func(nd *NodeDeploy) bool { return nd.State == StateError })
		if nd.ErrCode != code || !strings.Contains(nd.Message, "no progress") {
			t.Fatalf("%s = %s %q, want %s", h, nd.ErrCode, nd.Message, code)
		}
	}
	d := status(t, m)
	if d.Status != DeployFailed || d.Nodes["m"].State != StateDone {
		t.Fatalf("status = %q, master %s", d.Status, d.Nodes["m"].State)
	}
	if !strings.Contains(d.StatusReason, "failed (") {
		t.Fatalf("reason = %q", d.StatusReason)
	}
}

// A step that moves on before its limit is not failed by the next step's clock.
func TestStepLimitRestartsPerStep(t *testing.T) {
	cfg := Config{PreflightTimeout: 200 * time.Millisecond, RestoreTimeout: 200 * time.Millisecond, RebootTimeout: time.Hour, ApplyTimeout: time.Hour}
	m, _ := limitManager(t, cfg, false, "a", "a")
	m.PreflightProgress("cm", "a")
	time.Sleep(120 * time.Millisecond)
	m.Report("cm", "a", StateRestoring, "", nil)
	time.Sleep(120 * time.Millisecond)
	m.Report("cm", "a", StateRebooting, "", nil)
	time.Sleep(150 * time.Millisecond)
	if nd := status(t, m).Nodes["a"]; nd.State != StateRebooting {
		t.Fatalf("a = %s/%s, want rebooting", nd.State, nd.ErrCode)
	}
}

// A peer waiting for the master is on the master's clock, not its own.
func TestPeerWaitingForMasterIsNotTimed(t *testing.T) {
	lim := 100 * time.Millisecond
	cfg := Config{PreflightTimeout: time.Hour, RestoreTimeout: time.Hour, RebootTimeout: time.Hour, ApplyTimeout: lim}
	m, _ := limitManager(t, cfg, false, "a", "a", "b")
	m.Report("cm", "b", StateRebooting, "", nil)
	m.WaitForMaster("cm", "b")
	time.Sleep(3 * lim)
	if nd := status(t, m).Nodes["b"]; nd.State != StateWaiting {
		t.Fatalf("b = %s/%s, want waiting-controller", nd.State, nd.ErrCode)
	}
}

// Manual mode: a node holding for the operator's Next is not timed.
func TestManualHoldIsNotTimed(t *testing.T) {
	lim := 100 * time.Millisecond
	cfg := Config{PreflightTimeout: lim, RestoreTimeout: lim, RebootTimeout: lim, ApplyTimeout: lim}
	m, _ := limitManager(t, cfg, true, "a", "a")
	m.PreflightProgress("cm", "a")
	m.PreflightReport("cm", "a", passed)
	time.Sleep(3 * lim)
	if nd := status(t, m).Nodes["a"]; nd.State != StatePreflightOK {
		t.Fatalf("a = %s/%s, want preflight-ok held for the operator", nd.State, nd.ErrCode)
	}
}

// A run that leaves the master out lets its nodes apply: the master gate is
// open, in-band and on the BMC.
func TestSubsetWithoutMasterApplies(t *testing.T) {
	m, f := limitManager(t, Config{}, false, "a", "b", "c")
	waitGate(t, f, "b", gateStageApply, "deploy start without the master")
	waitGate(t, f, "c", gateStageApply, "deploy start without the master")
	m.Report("cm", "b", StateRebooting, "", nil)
	if hold := m.CheckIn("cm", "b"); hold {
		t.Fatal("peer held for a master that is not in the run")
	}
	if !m.ApplyProceed("cm", "b") {
		t.Fatal("apply not allowed")
	}
	m.Applied("cm", "b")
	m.Applied("cm", "c")
	if d := status(t, m); d.Status != DeployDone {
		t.Fatalf("status = %q, want done", d.Status)
	}
}

// Manual mode without the master: the apply-master step has nothing to wait for.
func TestSubsetWithoutMasterManualAdvances(t *testing.T) {
	m, f := limitManager(t, Config{}, true, "a", "b")
	m.PreflightProgress("cm", "b")
	m.PreflightReport("cm", "b", passed)
	for _, st := range []State{"", StateRebooting, StateWaiting} {
		if st != "" {
			m.Report("cm", "b", st, "", nil)
		}
		if _, err := m.AdvanceStep("cm"); err != nil {
			t.Fatalf("advance at %q: %v", st, err)
		}
	}
	if _, step := m.ManualState("cm"); step != StepApplyMaster {
		t.Fatalf("step = %d, want %d", step, StepApplyMaster)
	}
	if _, err := m.AdvanceStep("cm"); err != nil {
		t.Fatalf("apply-master step did not complete without a master: %v", err)
	}
	waitGate(t, f, "b", gateStageApply, "apply-rest")
}

// A preflight re-run asked by the operator starts the preflight clock again.
func TestRekickRestartsPreflightLimit(t *testing.T) {
	lim := 300 * time.Millisecond
	m, _ := limitManager(t, Config{PreflightTimeout: lim}, false, "a", "a")
	m.PreflightProgress("cm", "a")
	time.Sleep(200 * time.Millisecond)
	if err := m.RekickPreflight("cm", "a"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if nd := status(t, m).Nodes["a"]; nd.State != StatePreflighting {
		t.Fatalf("a = %s/%s 400 ms in, 200 ms after the re-run; want preflighting", nd.State, nd.ErrCode)
	}
	waitNode(t, m, "cm", "a", "limit after the re-run", func(nd *NodeDeploy) bool { return nd.ErrCode == ErrPFTimeout })
}

func TestWaitedWords(t *testing.T) {
	if got := waited(90 * time.Minute); got != "90 minutes" {
		t.Fatal(got)
	}
}
