package orchestrator

import (
	"errors"
	"strings"
	"sync"
	"testing"
)

// A deploy that was running when the process died is marked failed per node at
// the next start; finished nodes and finished deploys are left alone.
func TestRecoverInterruptedFailsUnfinishedDeploys(t *testing.T) {
	old := newTestManager(t, NewFakeExecutor())
	running := &Deploy{ClusterID: "c-run", Master: "n1", Nodes: map[string]*NodeDeploy{
		"n1": {Hostname: "n1", State: StateDone},
		"n2": {Hostname: "n2", State: StateNetbooting},
		"n3": {Hostname: "n3", State: StateWaiting},
		"n4": {Hostname: "n4", State: StateError, ErrCode: ErrPXETimeout, Message: "no lease"},
	}}
	finished := &Deploy{ClusterID: "c-done", Nodes: map[string]*NodeDeploy{
		"n1": {Hostname: "n1", State: StateDone, UpdatedAt: "2026-01-01T00:00:00Z"},
	}}
	for _, d := range []*Deploy{running, finished} {
		if err := old.store.Save(d); err != nil {
			t.Fatal(err)
		}
	}
	// A saved set_ready input sits next to the records and is not a deploy.
	if err := old.store.SaveSetReady("c-run", SetReadyInput{CIDR: "10.0.0.0/16"}); err != nil {
		t.Fatal(err)
	}

	m := NewManager(old.store, NewFakeExecutor(), Config{})
	if got := m.RecoverInterrupted(); len(got) != 1 || got[0] != "c-run" {
		t.Fatalf("RecoverInterrupted = %v, want [c-run]", got)
	}

	d, err := m.Status("c-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"n2", "n3"} {
		nd := d.Nodes[h]
		if nd.State != StateError || nd.ErrCode != ErrInterrupted || !strings.Contains(nd.Message, "driver restart") {
			t.Fatalf("%s = %s/%s %q, want error/%s naming the driver restart", h, nd.State, nd.ErrCode, nd.Message, ErrInterrupted)
		}
	}
	if nd := d.Nodes["n1"]; nd.State != StateDone {
		t.Fatalf("finished node changed: %s", nd.State)
	}
	if nd := d.Nodes["n4"]; nd.ErrCode != ErrPXETimeout || nd.Message != "no lease" {
		t.Fatalf("already-failed node overwritten: %s %q", nd.ErrCode, nd.Message)
	}
	if m.HasActiveDeploy("c-run") {
		t.Fatal("interrupted deploy still counted as active")
	}
	if fd, _ := m.Status("c-done"); fd.Nodes["n1"].UpdatedAt != "2026-01-01T00:00:00Z" {
		t.Fatal("finished deploy was rewritten")
	}
	if in, ok := m.store.LoadSetReady("c-run"); !ok || in.CIDR != "10.0.0.0/16" {
		t.Fatalf("set_ready input damaged: %+v", in)
	}
	// Nothing left on a second start.
	if got := m.RecoverInterrupted(); len(got) != 0 {
		t.Fatalf("second RecoverInterrupted = %v, want none", got)
	}
}

// A re-run works after recovery.
func TestRedeployAfterRecoverInterrupted(t *testing.T) {
	m := newSettleManager(t)
	if err := m.store.Save(&Deploy{ClusterID: "cm", Nodes: map[string]*NodeDeploy{"m": {Hostname: "m", State: StateRestoring}}}); err != nil {
		t.Fatal(err)
	}
	m.RecoverInterrupted()
	if _, err := m.Start("cm", []Node{{Hostname: "m", MachineID: "1"}}, "m", nil, false, "", false, false); err != nil {
		t.Fatal(err)
	}
	if !m.HasActiveDeploy("cm") {
		t.Fatal("re-run did not start")
	}
}

// lockFlipper refuses a flip while an earlier one is not restored, like the
// real PXE lock.
type lockFlipper struct {
	mu    sync.Mutex
	held  bool
	flips int
}

func (f *lockFlipper) Flip(_, _ string) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.held {
		return nil, errors.New("PXE default is busy")
	}
	f.held = true
	f.flips++
	return func() {
		f.mu.Lock()
		f.held = false
		f.mu.Unlock()
	}, nil
}

// Starting a cluster again while its own run still holds the PXE default must
// release that hold first, not be refused by it and lose the record.
func TestRedeployDuringOwnNetbootIsNotRefused(t *testing.T) {
	m := newSettleManager(t)
	// Never leaves netboot, so the first run's flip stays held.
	m.exec.(*FakeExecutor).StepsToDone = 1 << 30
	lf := &lockFlipper{}
	m.SetPXEFlipper(lf)
	nodes := []Node{{Hostname: "m", MachineID: "1"}}
	for i := 1; i <= 5; i++ {
		if _, err := m.Start("cm", nodes, "m", nil, false, "img", false, false); err != nil {
			t.Fatalf("start %d refused by the cluster's own flip: %v", i, err)
		}
		if _, err := m.store.Load("cm"); err != nil {
			t.Fatalf("start %d: deploy record lost: %v", i, err)
		}
	}
	// Cancel then start again right away: same hold, same rule.
	m.Cancel("cm")
	if _, err := m.Start("cm", nodes, "m", nil, false, "img", false, false); err != nil {
		t.Fatalf("start after cancel refused: %v", err)
	}
	if lf.flips != 6 {
		t.Fatalf("flips = %d, want 6", lf.flips)
	}
	m.Cancel("cm")
	waitUntil(t, func() bool { lf.mu.Lock(); defer lf.mu.Unlock(); return !lf.held })
}

// Another cluster's hold is still a refusal.
func TestDeployStillRefusedByAnotherClustersFlip(t *testing.T) {
	m := newSettleManager(t)
	m.exec.(*FakeExecutor).StepsToDone = 1 << 30
	m.SetPXEFlipper(&lockFlipper{})
	if _, err := m.Start("cm", []Node{{Hostname: "m", MachineID: "1"}}, "m", nil, false, "img", false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Start("ca", []Node{{Hostname: "a", MachineID: "2"}}, "a", nil, false, "img", false, false); err == nil {
		t.Fatal("second cluster flipped over the first cluster's hold")
	}
	if !m.HasActiveDeploy("cm") {
		t.Fatal("first cluster's deploy was disturbed")
	}
}
