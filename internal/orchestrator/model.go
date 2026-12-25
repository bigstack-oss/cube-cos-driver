// Package orchestrator drives zero-touch cluster deployment: per-node state
// machines take a node from power-on through PXE imaging (over IPMI), then the
// phone-home agent reports the snapshot apply. Hardware/agent I/O is behind
// interfaces so tests never touch a real BMC or node.
package orchestrator

import (
	"slices"
	"strings"
)

type State string

const (
	StatePending      State = "pending"
	StateBMCPreflight State = "bmc-preflight"
	StateSetBootPXE   State = "set-boot-pxe"
	StatePowerCycle   State = "power-cycle"
	StateNetbooting   State = "netbooting"
	// Installer (pre-restore) phase, driven by `agent --preflight`.
	StatePreflighting State = "preflighting"  // configuring topology + pinging matrix
	StatePreflightOK  State = "preflight-ok"  // own matrix green; waiting for green light 1
	StateRestoring    State = "restoring"     // received GL1; imaging self
	StateRebooting    State = "rebooting"     // restore done; rebooting into installed OS
	StateImaging      State = "imaging"       // (legacy observe stage)
	StateImaged       State = "imaged"        // (legacy observe stage)
	StateCheckedIn    State = "checked-in"    // installed agent phoned home; waiting for GL2
	StateNetPreflight State = "net-preflight" // (legacy pre-apply gate)
	// StateWaiting: a non-master node has checked in but must wait for the
	// master node to finish its FTS before applying (green light 2).
	StateWaiting  State = "waiting-controller"
	StateApplying State = "applying"
	StateApplied  State = "applied"
	StateDone     State = "done"
	StateError    State = "error"
)

// Stage is the coarse install progress observed on the pxeserver.
type Stage string

const (
	StageNone    Stage = "none"
	StageDHCP    Stage = "dhcp"    // node's MAC took a DHCP lease
	StageImaging Stage = "imaging" // node is fetching the install media
	StageDone    Stage = "done"    // media fully fetched
)

// Node is the executor's view of one node to deploy.
type Node struct {
	Hostname   string `json:"hostname"`
	MachineID  string `json:"machineId"`
	BMCAddress string `json:"bmcAddress"`
	BMCUser    string `json:"bmcUser"`
	BMCPass    string `json:"-"`
	// BMCCipher pins the IPMI cipher suite (e.g. 17); 0 lets the library try all.
	// Pinning cuts the suite-fallback that amplifies session exhaustion.
	BMCCipher int      `json:"bmcCipher,omitempty"`
	MACs      []string `json:"macs"`
	OSDisk    string   `json:"osDisk"`
}

// PreflightResult is one target's connectivity/time check from the agent.
type PreflightResult struct {
	Target string `json:"target"` // e.g. "gateway 10.0.0.254" or "time skew"
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// NodePreflight is the installer-phase (pre-restore) validation outcome for one
// node: carrier on bond members, clock skew vs the server, and the peer/gateway
// ping matrix.
type NodePreflight struct {
	CarrierOK    bool              `json:"carrierOk"`
	ClockSkewSec float64           `json:"clockSkewSec"`
	Matrix       []PreflightResult `json:"matrix,omitempty"`
	Passed       bool              `json:"passed"`
	ReportedAt   string            `json:"reportedAt"`
}

type NodeDeploy struct {
	Hostname  string  `json:"hostname"`
	MachineID string  `json:"machineId"`
	State     State   `json:"state"`
	Message   string  `json:"message,omitempty"`
	ErrCode   ErrCode `json:"errCode,omitempty"`
	// FailedIn is the state a node was in when the driver failed it because
	// the master failed.
	FailedIn State `json:"failedIn,omitempty"`
	// StoppedIn is the state a node was in when the driver stopped it: a
	// cancel, a failure the driver declared, or a driver restart.
	StoppedIn State `json:"stoppedIn,omitempty"`
	// RestoreAfterStop is what the server's restore did although the node was
	// stopped; empty when the stop came in time.
	RestoreAfterStop RestoreAfterStop  `json:"restoreAfterStop,omitempty"`
	Preflight        []PreflightResult `json:"preflight,omitempty"`
	// InstallerPreflight is the pre-restore fabric-validation result (nil until
	// the installer agent reports).
	InstallerPreflight *NodePreflight `json:"installerPreflight,omitempty"`
	// RekickSeq increments when the operator asks this node's parked installer
	// agent to redo preflight from check-in (fresh bundle + snapshot) — no
	// PXE reboot. The agent sees it in every report response.
	RekickSeq int64 `json:"rekickSeq,omitempty"`
	// Gates is the ledger of gate stages authorized for this node so far
	// (1=restore, 2=reboot, 3=apply, 4=set-ready). The driver re-asserts the
	// whole set on the BMC, so a SEL that lost records — a wipe, a BMC reset —
	// can't strand the node waiting on a gate it was already granted.
	Gates []int `json:"gates,omitempty"`
	// GateAck is the subset of Gates last confirmed to be readable in the node's
	// SEL. A gate the node can't see is a gate it will wait on forever, so the
	// UI reports "waiting for the gate" rather than the phase it authorized.
	GateAck []int `json:"gateAck,omitempty"`
	// SELAnchor is the RecordID of the last SEL entry present on this node's BMC
	// right after the deploy-start ClearSEL. The OOB observer ignores every
	// record up to and including it (in log order), so a prior run's leftover
	// status can't replay. It is a record handle, NOT a clock — freshness must
	// not depend on the BMC RTC agreeing with the driver (BMC RTCs are routinely
	// hours off, which silently killed the timestamp-based filter this replaced).
	// 0 means the SEL was empty at capture (clean clear) → consider all records.
	SELAnchor uint16 `json:"selAnchor,omitempty"`
	UpdatedAt string `json:"updatedAt"`
	// Derived, read-only view for the UI (filled by snapshot()).
	Light1   Light       `json:"light1"`
	Light2   Light       `json:"light2"`
	Phase    Phase       `json:"phase"`
	Progress []PhaseCell `json:"progress"`
}

// RestoreAfterStop says how far a stopped node's restore got or may get. A
// stop does not reach an installer that has already read its go to restore.
type RestoreAfterStop string

const (
	RestorePossible RestoreAfterStop = "possible" // had the go, may not have read it yet
	RestoreRunning  RestoreAfterStop = "running"  // restore had started; not stopped
	RestoreFinished RestoreAfterStop = "done"     // restore finished, before or after the stop
)

// restoreAfterStop classifies a node about to be stopped in state prev with
// the gate ledger it has at that moment.
func restoreAfterStop(prev State, gates []int) RestoreAfterStop {
	switch {
	case prev == StateRestoring:
		return RestoreRunning
	case afterPreflight(prev):
		return RestoreFinished
	case prev == StatePreflightOK && slices.Contains(gates, int(gateStageRestore)):
		return RestorePossible
	}
	return ""
}

// Node-message suffixes for a stop that did not, or may not, come in time.
const (
	restoreRunningNote  = "; the restore had already started on this server: its disks are being overwritten and that cannot be stopped from the driver — treat the server as wiped"
	restoreFinishedNote = "; the restore had already finished on this server: its disks have been overwritten — treat the server as wiped"
	restorePossibleNote = "; this server already had its go to restore and may not have been stopped — check its console"
)

// withStopNote adds to msg what the stop could not undo.
func withStopNote(msg string, r RestoreAfterStop) string {
	note := ""
	switch r {
	case RestoreRunning:
		note = restoreRunningNote
	case RestoreFinished:
		note = restoreFinishedNote
	case RestorePossible:
		note = restorePossibleNote
	default:
		return msg
	}
	return strings.TrimSuffix(msg, ".") + note
}

// PhaseCell is one segment of the per-node progress strip shown in the deploy
// UI: preflight → restore → reboot → apply, each pending → active → done/error.
type PhaseCell struct {
	Name   string     `json:"name"`
	Status CellStatus `json:"status"`
}

// CellStatus is the traffic-light state of a single progress cell.
type CellStatus string

const (
	CellPending CellStatus = "pending" // grey — not reached
	CellActive  CellStatus = "active"  // yellow — in progress
	CellDone    CellStatus = "done"    // green — complete
	CellError   CellStatus = "error"   // red — failed here
)

// Light is a traffic-light status for the two deploy gates.
type Light string

const (
	LightRed    Light = "red"    // failed
	LightYellow Light = "yellow" // in progress / waiting
	LightGreen  Light = "green"  // passed
	LightOff    Light = "off"    // not reached yet
)

// Phase is the coarse per-node stage shown in the deploy UI.
type Phase string

const (
	PhaseBoot         Phase = "boot"          // netbooting from the pxeserver
	PhasePreflightNet Phase = "preflight-net" // configuring topology + ping matrix
	PhaseTimeSync     Phase = "time"          // clock sync / skew gate
	PhaseWaitMaster   Phase = "wait-for-master"
	PhaseApplying     Phase = "applying" // applying snapshot / FTS
	PhaseDone         Phase = "done"
	PhaseError        Phase = "error"
)

// lights derives (light1, light2) from a node's state + preflight result.
// Light 1 = network preflight (fabric + carrier + skew). Light 2 = apply gate.
func (nd *NodeDeploy) lights() (Light, Light) {
	if nd.State == StateError {
		// A post-reboot apply failure is red on light 2 (light 1 already
		// passed). Everything earlier (BMC/PXE/preflight) is red on light 1.
		if strings.HasPrefix(string(nd.ErrCode), "APPLY_") || pipelineRank(nd.FailedIn) >= 5 {
			return LightGreen, LightRed
		}
		return LightRed, LightOff
	}
	l1 := LightOff
	switch nd.State {
	case StatePending, StateBMCPreflight, StateSetBootPXE, StatePowerCycle, StateNetbooting:
		l1 = LightOff
	case StatePreflighting:
		l1 = LightYellow
	default:
		l1 = LightGreen // preflight-ok and everything after it cleared GL1
	}
	l2 := LightOff
	switch nd.State {
	case StateCheckedIn, StateWaiting, StateNetPreflight:
		l2 = LightYellow
	case StateApplying, StateApplied:
		l2 = LightYellow
	case StateDone:
		l2 = LightGreen
	}
	return l1, l2
}

// phase derives the coarse UI phase from a node's state.
func (nd *NodeDeploy) phase() Phase {
	switch nd.State {
	case StatePending, StateBMCPreflight, StateSetBootPXE, StatePowerCycle, StateNetbooting, StateImaging, StateImaged:
		return PhaseBoot
	case StatePreflighting, StatePreflightOK, StateRestoring, StateRebooting:
		return PhasePreflightNet
	case StateCheckedIn, StateWaiting:
		return PhaseWaitMaster
	case StateNetPreflight, StateApplying, StateApplied:
		return PhaseApplying
	case StateDone:
		return PhaseDone
	case StateError:
		return PhaseError
	}
	return PhaseBoot
}

// pipelineRank places a state on the linear install pipeline so progress cells
// can classify each phase as pending/active/done.
func pipelineRank(s State) int {
	switch s {
	case StatePreflighting:
		return 1
	case StatePreflightOK:
		return 2
	case StateRestoring:
		return 3
	case StateRebooting:
		return 4
	case StateCheckedIn, StateWaiting, StateNetPreflight:
		return 5
	case StateApplying, StateApplied:
		return 6
	case StateDone:
		return 7
	default: // pending/bmc/pxe/power/netbooting/imaging
		return 0
	}
}

// progress builds the per-node strip: preflight → restore → reboot → apply, and
// for the master a trailing set-ready cell (it runs cluster set_ready as the
// final step). A cell is done once the pipeline is past it, active while in it,
// and pending before. On error the failing cell is red and later cells stay
// pending. A node stopped while restoring shows the restore as still active,
// and as done once its installer reported it.
func (nd *NodeDeploy) progress(isMaster, setReadyActive, setReadyDone bool) []PhaseCell {
	cell := func(name string, activeRank, doneRank int) PhaseCell {
		r := pipelineRank(nd.State)
		st := CellPending
		if r >= doneRank {
			st = CellDone
		} else if r >= activeRank {
			st = CellActive
		}
		return PhaseCell{Name: name, Status: st}
	}
	// preflight active at rank 1, done at >=2; restore 3/>=4; reboot 4/>=5;
	// apply 5..6 active, done at 7.
	pre := cell("preflight", 1, 2)
	res := cell("restore", 3, 4)
	reb := cell("reboot", 4, 5)
	app := cell("apply", 5, 7)

	if nd.State == StateError {
		ec := string(nd.ErrCode)
		failedRank := pipelineRank(nd.FailedIn)
		if nd.StoppedIn != "" {
			failedRank = pipelineRank(nd.StoppedIn)
		}
		switch {
		case strings.HasPrefix(ec, "APPLY_"), failedRank >= 5:
			pre.Status, res.Status, reb.Status, app.Status = CellDone, CellDone, CellDone, CellError
		case strings.HasPrefix(ec, "REBOOT_"), failedRank == 4:
			pre.Status, res.Status, reb.Status = CellDone, CellDone, CellError
		case strings.HasPrefix(ec, "RESTORE_"):
			pre.Status, res.Status = CellDone, CellError
		case failedRank == 3: // stopped by the driver; the restore goes on
			pre.Status, res.Status = CellDone, CellActive
		default: // BMC_/PXE_/PF_ — failed before restore
			pre.Status = CellError
		}
		if nd.RestoreAfterStop == RestoreFinished && failedRank < 4 {
			pre.Status, res.Status = CellDone, CellDone
		}
	}
	cells := []PhaseCell{pre, res, reb, app}
	if isMaster {
		// set-ready runs on the master after it (and the peers) have applied:
		// pending until the master finishes applying, active while set_ready
		// runs, done once the cluster reports ready.
		// Mirror the apply cell: active (pulsing) while set_ready runs, green
		// only once the master reports it finished — NOT off the earlier
		// cluster-health check.
		sr := PhaseCell{Name: "set-ready", Status: CellPending}
		switch {
		case setReadyDone:
			sr.Status = CellDone
		case setReadyActive:
			sr.Status = CellActive
		}
		cells = append(cells, sr)
	}
	return cells
}

// isPreRestore reports whether a state is in the installer (pre-restore) phase.
func isPreRestore(s State) bool {
	switch s {
	case StatePending, StateBMCPreflight, StateSetBootPXE, StatePowerCycle,
		StateNetbooting, StatePreflighting, StatePreflightOK, StateRestoring, StateRebooting:
		return true
	}
	return false
}

// bootArmed reports whether a node in state s has the install boot's
// persistent network-boot flag set and not yet confirmed back on disk.
func bootArmed(s State) bool {
	switch s {
	case StateSetBootPXE, StatePowerCycle, StateNetbooting, StateImaging, StateImaged,
		StatePreflighting, StatePreflightOK, StateRestoring, StateRebooting:
		return true
	}
	return false
}

// DeployStatus is the overall result of a deploy, derived from its nodes.
type DeployStatus string

const (
	DeployRunning   DeployStatus = "running"   // no node failed, not all done
	DeployFailed    DeployStatus = "failed"    // a node is in error
	DeployDone      DeployStatus = "done"      // every node is done
	DeployCancelled DeployStatus = "cancelled" // stopped by the operator
)

type Deploy struct {
	ClusterID string `json:"clusterId"`
	StartedAt string `json:"startedAt"`
	// Status and StatusReason (computed) are the overall result and, when it
	// is failed or cancelled, the node and code behind it.
	Status       DeployStatus `json:"status"`
	StatusReason string       `json:"statusReason,omitempty"`
	// Master is the node whose FTS must complete before others apply.
	Master string                 `json:"master"`
	Nodes  map[string]*NodeDeploy `json:"nodes"` // by hostname
	// VerifyTargets are cluster-wide reachability targets (control VIP +
	// node mgmt IPs) tested only once every node reaches done.
	VerifyTargets []string `json:"verifyTargets,omitempty"`
	// ClusterReady + Verify hold the Tier-2 whole-cluster check result.
	ClusterReady bool              `json:"clusterReady"`
	Verify       []PreflightResult `json:"verify,omitempty"`
	// SetReadyDone is set when the master reports cluster set_ready finished
	// (distinct from ClusterReady, the health check, which can pass earlier).
	// It greens the master's set-ready cell.
	SetReadyDone bool `json:"setReadyDone"`
	// Manual gates the deploy step-by-step: the operator advances ManualStep
	// via AdvanceStep, and each phase barrier holds until the step reaches it.
	// 1=preflight 2=restore 3=reboot 4=apply-master 5=apply-rest+set_ready.
	Manual     bool `json:"manual"`
	ManualStep int  `json:"manualStep,omitempty"`
	// CanAdvance (computed) reports whether the current manual step's nodes have
	// reached its state, so the UI can gate the operator's Next button.
	CanAdvance bool `json:"canAdvance"`
	// OptOutRepair (hidden, driver-API only): when set, the phone-home agent
	// drops the persistent /etc/appliance/state/cube_repair_optout marker so
	// cluster_check_repair_async + health auto_repair no-op -- faster iteration,
	// raw post-set_ready state stays visible. A non-opt-out deploy clears it.
	OptOutRepair bool `json:"optOutRepair,omitempty"`
	// SimulateAirgap (hidden, driver-API only): when set, the phone-home agent
	// applies + holds cubecos's CUBE_AIRGAP egress block for the whole install so
	// any step reaching the internet fails. Left in place after set_ready; cleared
	// with `cubectl exec -p 'hex_sdk airgap_sim_clear'`.
	SimulateAirgap bool `json:"simulateAirgap,omitempty"`
}

// Manual-deploy step cursor values (Deploy.ManualStep).
const (
	StepPreflight   = 1 // preflight running; Next authorizes restore
	StepRestore     = 2 // restore authorized; Next authorizes reboot
	StepReboot      = 3 // reboot authorized; Next authorizes master apply
	StepApplyMaster = 4 // master apply authorized; Next authorizes apply-rest
	StepApplyRest   = 5 // peers apply authorized; Next authorizes set_ready
	StepSetReady    = 6 // set_ready authorized (final)
)

// terminal reports whether a node state needs no further engine stepping.
func terminal(s State) bool {
	return s == StateError || s == StateDone
}
