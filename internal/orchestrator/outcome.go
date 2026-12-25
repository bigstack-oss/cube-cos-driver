package orchestrator

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// masterInRun reports whether the deploy's master is one of its nodes. A run
// that leaves the master out redeploys nodes of a cluster whose master is
// already installed.
func masterInRun(d *Deploy) bool {
	return d.Master != "" && d.Nodes[d.Master] != nil
}

// deployStatus derives the overall result of a deploy and its reason.
func deployStatus(d *Deploy) (DeployStatus, string) {
	var failed []string
	done, cancelled := len(d.Nodes) > 0, false
	for host, nd := range d.Nodes {
		if nd.State != StateDone {
			done = false
		}
		if nd.State != StateError {
			continue
		}
		if nd.ErrCode == ErrCancelled || nd.ErrCode == ErrCancelledTooLate {
			cancelled = true
		}
		if nd.ErrCode != ErrMasterFailed {
			failed = append(failed, host)
		}
	}
	if done {
		return DeployDone, ""
	}
	if cancelled {
		return DeployCancelled, "cancelled by the operator" + notStoppedReason(d, "")
	}
	if nd := d.Nodes[d.Master]; nd != nil && nd.State == StateError {
		return DeployFailed, failureReason("master "+d.Master, nd, 0) + notStoppedReason(d, d.Master)
	}
	if len(failed) == 0 {
		for _, nd := range d.Nodes {
			if nd.State == StateError {
				return DeployFailed, nd.Message
			}
		}
		return DeployRunning, ""
	}
	sort.Strings(failed)
	return DeployFailed, failureReason("node "+failed[0], d.Nodes[failed[0]], len(failed)-1) + notStoppedReason(d, failed[0])
}

// notStoppedReason names the stopped nodes whose restore the stop did not, or
// may not, reach. skip is the node whose own message the reason already has.
// Empty when every stop came in time.
func notStoppedReason(d *Deploy, skip string) string {
	by := map[RestoreAfterStop][]string{}
	for host, nd := range d.Nodes {
		if host != skip && nd.State == StateError && nd.RestoreAfterStop != "" {
			by[nd.RestoreAfterStop] = append(by[nd.RestoreAfterStop], host)
		}
	}
	var parts []string
	for _, p := range []struct {
		r    RestoreAfterStop
		text string
	}{
		{RestoreRunning, "restore not stopped, still running on %s"},
		{RestoreFinished, "disks already overwritten on %s"},
		{RestorePossible, "may not have been stopped: %s"},
	} {
		if hosts := by[p.r]; len(hosts) > 0 {
			sort.Strings(hosts)
			parts = append(parts, fmt.Sprintf(p.text, strings.Join(hosts, ", ")))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " — " + strings.Join(parts, "; ")
}

func failureReason(who string, nd *NodeDeploy, more int) string {
	s := fmt.Sprintf("%s failed (%s)", who, nd.ErrCode)
	if nd.Message != "" {
		s += ": " + nd.Message
	}
	if more > 0 {
		s += fmt.Sprintf(" — and %d more node(s) failed", more)
	}
	return s
}

// failNodeLocked puts a live node in error by the driver's own verdict. A node
// that has not begun to restore loses its go records; the returned node, when
// ok, still has them on its BMC. Caller holds m.mu and persists.
func (m *Manager) failNodeLocked(d *Deploy, nd *NodeDeploy, code ErrCode, msg string) (revoke Node, ok bool) {
	prev := nd.State
	late := restoreAfterStop(prev, nd.Gates)
	if !afterPreflight(prev) {
		if n, found := m.nodes[d.ClusterID][nd.Hostname]; found && m.gate != nil && len(nd.Gates) > 0 {
			revoke, ok = n, true
		}
		nd.Gates, nd.GateAck = nil, nil
	}
	if bootArmed(prev) {
		m.wg.Add(1)
		go m.resetBootDisk(d, nd.Hostname)
	}
	nd.State = StateError
	nd.ErrCode = code
	nd.StoppedIn, nd.RestoreAfterStop = prev, late
	nd.Message = withStopNote(msg, late)
	nd.UpdatedAt = nowUTC()
	return revoke, ok
}

// failPeersLocked fails every live node of a run whose master is in error:
// none of them can join the cluster without it. Caller holds m.mu.
func (m *Manager) failPeersLocked(d *Deploy) {
	master := d.Nodes[d.Master]
	if master == nil || master.State != StateError || master.ErrCode == ErrCancelled {
		return
	}
	msg := fmt.Sprintf("master %s failed (%s) — this node cannot join the cluster without it; fix the master, then deploy the cluster again", d.Master, master.ErrCode)
	var revoke []Node
	hit := 0
	for host, nd := range d.Nodes {
		if host == d.Master || terminal(nd.State) {
			continue
		}
		nd.FailedIn = nd.State
		if n, ok := m.failNodeLocked(d, nd, ErrMasterFailed, msg); ok {
			revoke = append(revoke, n)
		}
		hit++
	}
	if hit == 0 {
		return
	}
	m.persistLocked(d)
	m.revokeGates(d, revoke)
	m.logf("orchestrator: deploy %s: master %s failed (%s), %d waiting node(s) marked failed, removing the gate records of %d",
		logSafe(d.ClusterID), logSafe(d.Master), logSafe(string(master.ErrCode)), hit, len(revoke))
}

// stepLimit returns the step a node is in, its time limit and the code a node
// that exceeds it gets. timed=false for a state that is not on a clock: one the
// boot loop already bounds, a final one, or one that waits for the operator or
// for the master.
func (m *Manager) stepLimit(d *Deploy, nd *NodeDeploy) (step string, limit time.Duration, code ErrCode, timed bool) {
	isMaster := nd.Hostname == d.Master
	switch nd.State {
	case StateImaged:
		return "boot", m.cfg.StageTimeout, ErrPXETimeout, true
	case StatePreflighting:
		return "preflight", m.cfg.PreflightTimeout, ErrPFTimeout, true
	case StatePreflightOK:
		if d.Manual && d.ManualStep < StepRestore {
			return "", 0, "", false
		}
		return "preflight", m.cfg.PreflightTimeout, ErrPFTimeout, true
	case StateRestoring:
		if d.Manual && d.ManualStep < StepReboot {
			return "", 0, "", false
		}
		return "restore", m.cfg.RestoreTimeout, ErrRestoreTimeout, true
	case StateRebooting:
		return "reboot", m.cfg.RebootTimeout, ErrRebootTimeout, true
	case StateCheckedIn, StateWaiting, StateNetPreflight:
		if isMaster || !masterInRun(d) {
			if d.Manual && d.ManualStep < StepApplyMaster {
				return "", 0, "", false
			}
		} else if d.Nodes[d.Master].State != StateDone {
			return "", 0, "", false
		}
		if !isMaster && (m.manualGate || (d.Manual && d.ManualStep < StepApplyRest)) {
			return "", 0, "", false
		}
		return "apply start", m.cfg.ApplyTimeout, ErrApplyTimeout, true
	case StateApplying, StateApplied:
		return "apply", m.cfg.ApplyTimeout, ErrApplyTimeout, true
	}
	return "", 0, "", false
}

// stepMark is when the watchdog first saw a node in its current step. A
// preflight re-run starts the step again.
type stepMark struct {
	step   string
	rekick int64
	since  time.Time
}

// watchdogRound fails the nodes of run d that made no progress within their
// step's limit, and the peers of a failed master. It returns false once the
// run has no live node or is no longer the cluster's deploy.
func (m *Manager) watchdogRound(d *Deploy, seen map[string]stepMark, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deploys[d.ClusterID] != d {
		return false
	}
	m.failPeersLocked(d)
	var revoke []Node
	changed := false
	for host, nd := range d.Nodes {
		step, limit, code, timed := m.stepLimit(d, nd)
		if !timed {
			delete(seen, host)
			continue
		}
		mark, ok := seen[host]
		if !ok || mark.step != step || mark.rekick != nd.RekickSeq {
			seen[host] = stepMark{step: step, rekick: nd.RekickSeq, since: now}
			continue
		}
		if now.Sub(mark.since) < limit {
			continue
		}
		delete(seen, host)
		msg := fmt.Sprintf("no progress in %s for %s, the time limit of this step. Check the server's console, then deploy the cluster again.", step, waited(limit))
		if code == ErrPXETimeout {
			msg = fmt.Sprintf("timed out waiting for install: no check-in from the installer after %s. %s", waited(limit), m.noCheckinAdvice())
		}
		m.logf("orchestrator: deploy %s: %s made no progress in %s for %s, marked failed (%s)",
			logSafe(d.ClusterID), logSafe(host), step, waited(limit), code)
		if n, ok := m.failNodeLocked(d, nd, code, msg); ok {
			revoke = append(revoke, n)
		}
		changed = true
	}
	if changed {
		m.persistLocked(d)
		m.revokeGates(d, revoke)
		m.failPeersLocked(d)
	}
	return deployLive(d)
}

// runWatchdog checks the run's step limits every poll until it has ended.
func (m *Manager) runWatchdog(ctx context.Context, d *Deploy) {
	t := time.NewTicker(m.cfg.PollInterval)
	defer t.Stop()
	seen := map[string]stepMark{}
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if !m.watchdogRound(d, seen, now) {
				return
			}
		}
	}
}

// applyGateOpenLocked reports whether hostname may apply as far as the master
// is concerned: it is the master, the master is done, or the master is not
// part of this run.
func applyGateOpenLocked(d *Deploy, hostname string) bool {
	if hostname == d.Master || !masterInRun(d) {
		return true
	}
	return d.Nodes[d.Master].State == StateDone
}
