package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"
)

// Config tunes the engine's timing (small values in tests).
type Config struct {
	PollInterval time.Duration // Observe poll cadence
	StageTimeout time.Duration // max wait per install phase
	SkewLimitSec float64       // max tolerated clock skew for green light 1
	// PowerStagger spaces out per-node power-ons in a batch (inspect/deploy) so
	// many servers don't draw simultaneous inrush. 0 = no stagger (tests).
	PowerStagger time.Duration
	// GateRecheck is how often the driver re-verifies that a node's authorized
	// gate records are still on its BMC, and re-writes any that vanished.
	GateRecheck time.Duration
	// InspectTimeout bounds an inspect with no check-in. 0 = 15 min.
	InspectTimeout time.Duration
	// BootResetVerify is the wait between a boot-to-disk write and its
	// read-back; BootResetAttempts bounds the writes. 0 = 90 s and 4.
	BootResetVerify   time.Duration
	BootResetAttempts int
	// NoCheckinHint is how long a booting node may go without a check-in
	// before it carries a message saying what to check. 0 = 5 min.
	NoCheckinHint time.Duration
	// AnchorAttempts bounds the SEL anchor reads after the deploy-start clear;
	// AnchorRetryWait is the wait between them. 0 = 5 and 2 s.
	AnchorAttempts  int
	AnchorRetryWait time.Duration
	// PreflightTimeout, RestoreTimeout, RebootTimeout and ApplyTimeout bound how
	// long a node may stay in one step with no progress once its installer has
	// checked in. 0 = 30 min, 90 min, 30 min and 2 h.
	PreflightTimeout time.Duration
	RestoreTimeout   time.Duration
	RebootTimeout    time.Duration
	ApplyTimeout     time.Duration
}

func (c Config) withDefaults() Config {
	if c.PollInterval <= 0 {
		c.PollInterval = 3 * time.Second
	}
	if c.StageTimeout <= 0 {
		c.StageTimeout = 30 * time.Minute
	}
	if c.SkewLimitSec <= 0 {
		c.SkewLimitSec = 5
	}
	if c.GateRecheck <= 0 {
		c.GateRecheck = 30 * time.Second
	}
	if c.BootResetVerify <= 0 {
		c.BootResetVerify = 90 * time.Second
	}
	if c.BootResetAttempts <= 0 {
		c.BootResetAttempts = 4
	}
	if c.NoCheckinHint <= 0 {
		c.NoCheckinHint = 5 * time.Minute
	}
	if c.AnchorAttempts <= 0 {
		c.AnchorAttempts = 5
	}
	if c.AnchorRetryWait <= 0 {
		c.AnchorRetryWait = 2 * time.Second
	}
	if c.PreflightTimeout <= 0 {
		c.PreflightTimeout = 30 * time.Minute
	}
	if c.RestoreTimeout <= 0 {
		c.RestoreTimeout = 90 * time.Minute
	}
	if c.RebootTimeout <= 0 {
		c.RebootTimeout = 30 * time.Minute
	}
	if c.ApplyTimeout <= 0 {
		c.ApplyTimeout = 2 * time.Hour
	}
	return c
}

// Manager runs deploys for all clusters. Hardware calls go through Executor;
// the agent's checkin/report advance the post-imaging stages.
type Manager struct {
	store    *Store
	exec     Executor
	verifier Verifier
	sel      SELObserver
	gate     GateWriter
	cfg      Config
	// manualGate holds the peers at the apply gate: the master applying does NOT
	// auto-release them; the operator releases each via ReleaseNode.
	manualGate bool
	// advertise is the driver's node-reachable endpoint (IPv4:port), stamped
	// into each booting node's BMC SEL so the agent phones home to THIS driver
	// regardless of the shared PXE entry's driver_server=. Zero IP = disabled.
	advertiseIP   [4]byte
	advertisePort uint16
	// pxe flips the PXE default to an operator-picked image for a deploy/inspect
	// and restores it after the nodes boot. nil = image selection disabled.
	pxe PXEFlipper
	// flips holds each deploy's un-restored PXE flip by cluster id, so a new
	// start of the same cluster can release it before flipping again.
	flips map[string]*flipHold

	// wg tracks a deploy's background goroutines (per-node drivers + SEL poll) so
	// StopAll can wait for them to exit — otherwise they can still write the
	// deploy store after a caller (e.g. a test's temp-dir cleanup) tears down.
	wg sync.WaitGroup

	mu      sync.Mutex
	deploys map[string]*Deploy
	cancels map[string]context.CancelFunc
	// nodes keeps each run's Node (with BMC creds) by cluster→hostname, so the
	// master-first release can write the "go" SEL to non-masters' BMCs.
	nodes map[string]map[string]Node
	// setReady holds the operator's UI-supplied FTS finalize input per cluster;
	// the master agent polls it and runs `cluster set_ready`.
	setReady map[string]SetReadyInput
	// inspects tracks in-flight hardware-inspect boots by machine id.
	inspects map[string]*InspectStatus
	// inspectNodes keeps each in-flight inspect's Node (BMC creds) so the
	// persistent Force-PXE armed for the boot can be reset once it's terminal.
	inspectNodes map[string]Node
	// bootResets holds, per cluster, the stop for its boot-to-disk resets; a
	// new start of the cluster cancels it.
	bootResets map[string]bootResetScope
	// interrupted lists, per cluster, the nodes a restart caught while armed
	// for the network.
	interrupted map[string][]string
	// unrestored lists, per cluster, the nodes a restart caught before they
	// began to restore; their go records are taken back.
	unrestored map[string][]string
	// gateFails counts, per cluster and host, the gate re-checks that failed
	// in a row.
	gateFails map[string]map[string]int
	// logf writes the log lines tests read back.
	logf func(format string, a ...any)
	// onStop are run by StopAll after the deploys have stopped.
	onStop []func()
}

// OnStop registers fn to run at the end of StopAll: other background work of
// the process that must be over before its data dir goes away.
func (m *Manager) OnStop(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onStop = append(m.onStop, fn)
}

type bootResetScope struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// InspectStatus is the per-machine state of a hardware-inspect boot.
type InspectStatus struct {
	MachineID string `json:"machineId"`
	Label     string `json:"label"`
	State     string `json:"state"` // booting | reported | error
	Message   string `json:"message,omitempty"`
	UpdatedAt string `json:"updatedAt"`
}

// SetReadyInput is the operator's UI input for the one-time cluster set_ready
// (FTS finalize): create the shared external network + its CIDR/gateway/pool.
type SetReadyInput struct {
	Trigger        bool   `json:"trigger"`
	CreateExternal bool   `json:"createExternal"`
	CIDR           string `json:"cidr"`
	Gateway        string `json:"gateway"`
	IPRange        string `json:"ipRange"`
	// Ready reflects the master's result once set_ready has run.
	Ready   bool   `json:"ready"`
	Message string `json:"message,omitempty"`
}

func NewManager(store *Store, exec Executor, cfg Config) *Manager {
	return &Manager{
		store:        store,
		exec:         exec,
		verifier:     PingVerifier{},
		cfg:          cfg.withDefaults(),
		deploys:      map[string]*Deploy{},
		cancels:      map[string]context.CancelFunc{},
		nodes:        map[string]map[string]Node{},
		setReady:     map[string]SetReadyInput{},
		inspects:     map[string]*InspectStatus{},
		inspectNodes: map[string]Node{},
		flips:        map[string]*flipHold{},
		bootResets:   map[string]bootResetScope{},
		interrupted:  map[string][]string{},
		unrestored:   map[string][]string{},
		gateFails:    map[string]map[string]int{},
		logf:         log.Printf,
	}
}

// interruptedMsg is the per-node reason set by RecoverInterrupted.
const interruptedMsg = "interrupted by a driver restart — the deploy was not resumed; start it again"

// RecoverInterrupted fails every node that was still in progress when the last
// process stopped: nothing drives those deploys any more. Call it once at
// start-up, before serving. Returns the affected cluster ids.
func (m *Manager) RecoverInterrupted() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids, err := m.store.List()
	if err != nil {
		log.Printf("orchestrator: list deploy records: %v", err)
		return nil
	}
	var hit []string
	for _, id := range ids {
		d, err := m.store.Load(id)
		if err != nil || d.Nodes == nil {
			continue
		}
		changed := false
		for _, nd := range d.Nodes {
			if nd == nil || nd.State == StateDone || nd.State == StateError {
				continue
			}
			if bootArmed(nd.State) {
				m.interrupted[id] = append(m.interrupted[id], nd.Hostname)
			}
			nd.StoppedIn, nd.RestoreAfterStop = nd.State, restoreAfterStop(nd.State, nd.Gates)
			nd.Message = interruptedMsg
			if afterPreflight(nd.State) {
				// Its disk is already being written: leave its go records.
				nd.Message += alreadyInstallingNote
			} else {
				m.unrestored[id] = append(m.unrestored[id], nd.Hostname)
				nd.Gates, nd.GateAck = nil, nil
			}
			nd.Message = withStopNote(nd.Message, nd.RestoreAfterStop)
			nd.State = StateError
			nd.ErrCode = ErrInterrupted
			nd.UpdatedAt = nowUTC()
			changed = true
		}
		if changed {
			m.persistLocked(d)
			hit = append(hit, id)
		}
	}
	slices.Sort(hit)
	return hit
}

// alreadyInstallingNote marks a node a restart caught at restore or later.
const alreadyInstallingNote = "; the server was already installing when the driver restarted and may finish by itself"

// RevokeGatesAfterRestart removes the go records from the BMCs of the nodes of
// clusterID that RecoverInterrupted found before their restore: an installer
// that had checked in reads them from its BMC and would still restore. nodes
// carry the BMC details. A server that a newer run, another cluster's deploy
// or an inspect owns is left alone. Runs in the background, once per cluster.
func (m *Manager) RevokeGatesAfterRestart(clusterID string, nodes []Node) {
	m.mu.Lock()
	hosts := m.unrestored[clusterID]
	delete(m.unrestored, clusterID)
	if m.deploys[clusterID] != nil || m.gate == nil {
		hosts = nil
	}
	m.wg.Add(len(hosts))
	m.mu.Unlock()
	byHost := map[string]Node{}
	for _, n := range nodes {
		byHost[n.Hostname] = n
	}
	for _, host := range hosts {
		n, ok := byHost[host]
		owner := func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.deploys[clusterID] == nil && !m.bootTakenLocked(clusterID, n.MachineID)
		}
		go func() {
			defer m.wg.Done()
			if !ok {
				m.logf("gate revoke %s/%s: gate records NOT removed from the BMC: %s", logSafe(clusterID), logSafe(host), errNoBMCDetails)
			} else if m.clearGates(clusterID, n, owner) {
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.deploys[clusterID] != nil {
				return
			}
			d, lerr := m.store.Load(clusterID)
			if lerr != nil {
				return
			}
			if nd := d.Nodes[host]; nd != nil && nd.ErrCode == ErrInterrupted {
				nd.Message += gateRevokeNote
				m.persistLocked(d)
			}
		}()
	}
}

// ResetBootAfterRestart sets the boot device back to disk for the nodes of
// clusterID that RecoverInterrupted found armed for the network. nodes carry
// the BMC details; an armed node without them is told on its record. Runs in
// the background, once per cluster.
func (m *Manager) ResetBootAfterRestart(clusterID string, nodes []Node) {
	m.mu.Lock()
	hosts := m.interrupted[clusterID]
	delete(m.interrupted, clusterID)
	if m.deploys[clusterID] != nil {
		hosts = nil // a new run already owns the nodes
	}
	ctx := m.bootResetCtxLocked(clusterID)
	m.wg.Add(len(hosts))
	m.mu.Unlock()
	byHost := map[string]Node{}
	for _, n := range nodes {
		byHost[n.Hostname] = n
	}
	for _, host := range hosts {
		n, ok := byHost[host]
		owner := func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.deploys[clusterID] == nil && !m.bootTakenLocked(clusterID, n.MachineID)
		}
		go func() {
			defer m.wg.Done()
			err := errNoBMCDetails
			if ok {
				err = m.confirmBootDisk(ctx, clusterID, host, n, owner)
			}
			if !m.logBootResetFailure(clusterID, host, err) {
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.deploys[clusterID] != nil {
				return
			}
			d, lerr := m.store.Load(clusterID)
			if lerr != nil {
				return
			}
			if nd := d.Nodes[host]; nd != nil && nd.ErrCode == ErrInterrupted {
				nd.Message += bootResetNote(err)
				m.persistLocked(d)
			}
		}()
	}
}

// inspectCheckinTimeout bounds how long an inspect may sit "booting" with no
// check-in before it's marked errored (dead PSU, PXE failure, wrong network).
const inspectCheckinTimeout = 15 * time.Minute

// inspectTimeout is the no-check-in bound; tests shorten it via Config.
func (m *Manager) inspectTimeout() time.Duration {
	if m.cfg.InspectTimeout > 0 {
		return m.cfg.InspectTimeout
	}
	return inspectCheckinTimeout
}

// StartInspect force-PXEs + power-cycles each machine so it boots the installer
// in inventory mode (agent --inventory: report hardware, then halt). Progress is
// tracked per machine for the UI.
func (m *Manager) StartInspect(nodes []Node, labels map[string]string, image string) error {
	m.mu.Lock()
	// Keep what was there, so a refused start leaves a running inspect intact.
	prevStatus := map[string]*InspectStatus{}
	prevNode := map[string]Node{}
	for _, n := range nodes {
		if s, ok := m.inspects[n.MachineID]; ok {
			prevStatus[n.MachineID] = s
		}
		if pn, ok := m.inspectNodes[n.MachineID]; ok {
			prevNode[n.MachineID] = pn
		}
	}
	// Each run's timeout only expires its own status entry.
	runs := map[string]*InspectStatus{}
	for _, n := range nodes {
		st := &InspectStatus{
			MachineID: n.MachineID, Label: labels[n.MachineID], State: "booting", UpdatedAt: nowUTC(),
		}
		m.inspects[n.MachineID] = st
		runs[n.MachineID] = st
		m.inspectNodes[n.MachineID] = n
	}
	m.mu.Unlock()
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		ids[i] = n.MachineID
	}
	// Repoint the PXE default to the picked inspect image; restore once every
	// inspected machine has booted (reported) or errored. Abort if locked.
	// Inspect arms driver_server= (so the installer runs the inspect-check +
	// phones home) but NOT autoinstall — an inspect must never restore a disk.
	inspectArm := ""
	if url := m.driverURL(); url != "" {
		inspectArm = "driver_server=" + url
	}
	if err := m.flipForBoot(context.Background(), "", image, inspectArm, func() bool { return m.inspectsBooted(ids) }); err != nil {
		// Refused (e.g. PXE default busy): nothing booted, so put back the
		// previous state instead of erroring an inspect that may still be live.
		m.mu.Lock()
		for _, n := range nodes {
			if s, ok := prevStatus[n.MachineID]; ok {
				m.inspects[n.MachineID] = s
			} else {
				delete(m.inspects, n.MachineID)
			}
			if pn, ok := prevNode[n.MachineID]; ok {
				m.inspectNodes[n.MachineID] = pn
			} else {
				delete(m.inspectNodes, n.MachineID)
			}
		}
		m.mu.Unlock()
		return err
	}
	for i, n := range nodes {
		go func(n Node, idx int) {
			// Stagger power-ons so a batch doesn't hit simultaneous inrush.
			time.Sleep(time.Duration(idx) * m.cfg.PowerStagger)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if err := m.exec.SetBootPXE(ctx, n); err != nil {
				m.setInspect(n.MachineID, "error", err.Error())
				return
			}
			m.stampEndpoint(ctx, n) // tell the node which driver booted it
			if err := m.exec.PowerCycle(ctx, n); err != nil {
				m.setInspect(n.MachineID, "error", err.Error())
				return
			}
			// No-checkin timeout: if the node never boots to inspect (dead PSU,
			// PXE failure), don't leave it hanging "booting" — mark it error.
			time.Sleep(m.inspectTimeout())
			m.expireInspectRun(n.MachineID, runs[n.MachineID])
		}(n, i)
	}
	return nil
}

// inspectsBooted reports whether every listed machine has finished its inspect
// boot — reported inventory or errored (so the PXE flip can be restored).
func (m *Manager) inspectsBooted(machineIDs []string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, id := range machineIDs {
		s := m.inspects[id]
		if s == nil {
			continue
		}
		if s.State != "reported" && s.State != "error" {
			return false
		}
	}
	return true
}

// expireInspect marks an inspect as errored only if it never reported — a node
// that checked in and inventoried is already "reported" and left untouched.
func (m *Manager) expireInspect(machineID string) {
	m.mu.Lock()
	s := m.inspects[machineID]
	m.mu.Unlock()
	m.expireInspectRun(machineID, s)
}

// expireInspectRun expires run only while it is still the machine's current
// inspect, so an earlier run's timer cannot fail a newer inspect.
func (m *Manager) expireInspectRun(machineID string, run *InspectStatus) {
	m.mu.Lock()
	expired := false
	if s := m.inspects[machineID]; s != nil && s == run && s.State == "booting" {
		s.State = "error"
		s.Message = "no check-in within timeout — node did not boot to inspect (check power / PXE)"
		s.UpdatedAt = nowUTC()
		expired = true
	}
	m.mu.Unlock()
	if expired {
		go m.resetInspectBoot(machineID)
	}
}

func (m *Manager) setInspect(machineID, state, msg string) {
	m.mu.Lock()
	if s := m.inspects[machineID]; s != nil {
		s.State = state
		s.Message = msg
		s.UpdatedAt = nowUTC()
	}
	m.mu.Unlock()
	if state == "reported" || state == "error" {
		go m.resetInspectBoot(machineID)
	}
}

// resetInspectBoot clears the persistent Force-PXE armed for an inspect boot.
// Without it the node re-PXEs into the installer on its next power-on instead
// of booting its disk (deploys reset on restore-done; inspects must too).
func (m *Manager) resetInspectBoot(machineID string) {
	m.mu.Lock()
	n, ok := m.inspectNodes[machineID]
	delete(m.inspectNodes, machineID)
	m.mu.Unlock()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := m.exec.SetBootDisk(ctx, n); err != nil {
		log.Printf("inspect %s: resetting boot device to disk failed: %v", machineID, err)
	}
}

// IsInspecting reports whether a machine is in an active inspect boot (so the
// preflight checkin can tell it to inventory + halt rather than deploy).
func (m *Manager) IsInspecting(machineID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.inspects[machineID]
	return s != nil && s.State != "reported"
}

// InspectReported marks a machine's inspect complete (its hardware landed).
func (m *Manager) InspectReported(machineID string) { m.setInspect(machineID, "reported", "") }

// Inspects returns the current inspect statuses (for the UI).
func (m *Manager) Inspects() []InspectStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]InspectStatus, 0, len(m.inspects))
	for _, s := range m.inspects {
		out = append(out, *s)
	}
	return out
}

// SubmitSetReady stores the operator's set_ready input (from the UI) and arms
// the trigger the master agent is polling for.
func (m *Manager) SubmitSetReady(clusterID string, in SetReadyInput) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in.Trigger = true
	in.Ready = false // a fresh submit (new reimage) is not ready until it runs
	in.Message = ""
	// The network params only describe the shared external network — never keep
	// them without it, so no client can persist a createExternal=false + params
	// inconsistency (and set_ready isn't handed args that would force-create the
	// network against the operator's choice).
	if !in.CreateExternal {
		in.CIDR, in.Gateway, in.IPRange = "", "", ""
	}
	m.setReady[clusterID] = in
	if err := m.store.SaveSetReady(clusterID, in); err != nil {
		log.Printf("orchestrator: persist set-ready %s: %v", clusterID, err)
	}
}

// GetSetReady returns the current set_ready input/status for a cluster, lazily
// loading the persisted value (so it's pre-filled on a later reimage / after a
// restart, not just within the session that submitted it).
//
// Trigger is gated on ALL cluster nodes having finished their snapshot apply:
// the master polls this and runs `cluster set_ready` only when Trigger is set,
// so finalize (external network, cluster start) runs against a COMPLETE
// cluster — never on a lone master while peers are still applying.
// HasSetReady reports whether an operator set_ready spec exists for the
// cluster (submitted this run or persisted by a previous one).
func (m *Manager) HasSetReady(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.setReady[clusterID]; ok {
		return true
	}
	_, ok := m.store.LoadSetReady(clusterID)
	return ok
}

func (m *Manager) GetSetReady(clusterID string) SetReadyInput {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, ok := m.setReady[clusterID]
	if !ok {
		if loaded, lok := m.store.LoadSetReady(clusterID); lok {
			m.setReady[clusterID] = loaded
			in = loaded
			ok = true
		}
	}
	if !ok {
		return SetReadyInput{}
	}
	if in.Trigger && !m.allNodesAppliedLocked(clusterID) {
		in.Trigger = false // hold set_ready until every node is done
	}
	// Manual mode: also hold set_ready until the operator advances to its step
	// (peers apply at StepApplyRest; set_ready is the separate final step).
	if d := m.deploys[clusterID]; d != nil && d.Manual && d.ManualStep < StepSetReady {
		in.Trigger = false
	}
	return in
}

// maybeAutoSetReady, in AUTO mode, writes the master's set-ready gate/go once
// every node has applied — the offline trigger for the master's cluster
// set_ready (the master waits on this SEL, not the network). Manual mode uses
// AdvanceStep(StepSetReady) instead. Writing the go again is harmless.
func (m *Manager) maybeAutoSetReady(clusterID string) {
	m.mu.Lock()
	d := m.deploys[clusterID]
	if d == nil || d.Manual || !m.allNodesAppliedLocked(clusterID) {
		m.mu.Unlock()
		return
	}
	m.writeGosAsync(clusterID, m.gateTargetsLocked(clusterID, "master"), gateStageSetReady)
	m.mu.Unlock()
}

// allNodesAppliedLocked reports whether every node in the active deploy has
// finished applying (reached done). No active deploy → true (nothing to wait
// for, e.g. a standalone re-arm after a restart).
func (m *Manager) allNodesAppliedLocked(clusterID string) bool {
	d := m.deploys[clusterID]
	if d == nil || len(d.Nodes) == 0 {
		return true
	}
	for _, nd := range d.Nodes {
		if nd.State != StateDone {
			return false
		}
	}
	return true
}

// MarkReady records the master's set_ready result (cluster ready or not).
func (m *Manager) MarkReady(clusterID string, ok bool, msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := m.setReady[clusterID]
	in.Ready = ok
	in.Message = msg
	m.setReady[clusterID] = in
	// Stamp the live deploy so the master's set-ready cell greens on set_ready
	// completion (not the earlier cluster-health check).
	if d := m.deploys[clusterID]; d != nil {
		d.SetReadyDone = ok
		m.persistLocked(d)
	}
	if err := m.store.SaveSetReady(clusterID, in); err != nil {
		log.Printf("orchestrator: persist set-ready %s: %v", clusterID, err)
	}
}

// SetVerifier overrides the Tier-2 cluster reachability checker (tests inject
// a fake).
func (m *Manager) SetVerifier(v Verifier) { m.verifier = v }

// SetSELObserver enables the out-of-band SEL status poll (nil = disabled, the
// default, so CI never contacts a real BMC).
func (m *Manager) SetSELObserver(o SELObserver) { m.sel = o }

// SetAdvertise sets the driver's node-reachable endpoint (stamped into node
// SEL at boot). ip zero-value disables stamping.
func (m *Manager) SetAdvertise(ip [4]byte, port uint16) { m.advertiseIP, m.advertisePort = ip, port }

// PXEFlipper points the PXE default at the chosen image (or the current default
// when image=="") and injects armArgs — the zero-touch arming — into that
// entry, under the shared advisory lock. The restore func strips the args, puts
// the default back, and releases the lock. So the shared entry is armed only
// while this driver's deploy/inspect is booting.
type PXEFlipper interface {
	Flip(image, armArgs string) (restore func(), err error)
}

// driverURL is this driver's node-reachable HTTP endpoint (from --advertise),
// or "" if unset. Injected as driver_server= so a booting node phones home to
// THIS driver even on the shared PXE entry.
func (m *Manager) driverURL() string {
	if m.advertiseIP == ([4]byte{}) {
		return ""
	}
	return fmt.Sprintf("http://%d.%d.%d.%d:%d",
		m.advertiseIP[0], m.advertiseIP[1], m.advertiseIP[2], m.advertiseIP[3], m.advertisePort)
}

// SetPXEFlipper enables operator image selection for deploy/inspect.
func (m *Manager) SetPXEFlipper(p PXEFlipper) { m.pxe = p }

// flipForBoot repoints the PXE default to image (if selection is enabled and an
// image was picked) and starts a watcher that restores the default once every
// node in nodes has booted the image (reached preflight or errored) or the
// stage timeout elapses. Returns an error only if the flip itself fails (e.g.
// the advisory lock is held) — the caller aborts the run so nodes don't boot a
// stale default. A no-op (nil pxe / empty image) returns nil.
func (m *Manager) flipForBoot(ctx context.Context, clusterID, image, armArgs string, booted func() bool) error {
	if m.pxe == nil {
		return nil
	}
	// A new start of the same cluster first gives back its own earlier flip.
	m.releaseFlip(clusterID)
	undo, err := m.pxe.Flip(image, armArgs)
	if err != nil {
		return err
	}
	if undo == nil {
		return nil
	}
	hold := &flipHold{undo: undo}
	if clusterID != "" {
		m.mu.Lock()
		m.flips[clusterID] = hold
		m.mu.Unlock()
	}
	restore := func() {
		hold.restore()
		m.mu.Lock()
		if m.flips[clusterID] == hold {
			delete(m.flips, clusterID)
		}
		m.mu.Unlock()
	}
	go func() {
		deadline := time.Now().Add(m.cfg.StageTimeout + time.Minute)
		t := time.NewTicker(m.cfg.PollInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				restore()
				return
			case <-t.C:
			}
			if booted() || time.Now().After(deadline) {
				log.Printf("orchestrator: all nodes booted (or timeout) — restoring PXE default")
				restore()
				return
			}
		}
	}()
	return nil
}

// flipHold is one un-restored PXE flip; restore runs the undo once and makes
// every caller wait until it has finished.
type flipHold struct {
	once sync.Once
	undo func()
}

func (h *flipHold) restore() { h.once.Do(h.undo) }

// releaseFlip restores the flip a cluster's earlier deploy still holds, if any,
// and returns only once grub.cfg and the lock are back.
func (m *Manager) releaseFlip(clusterID string) {
	m.mu.Lock()
	hold := m.flips[clusterID]
	delete(m.flips, clusterID)
	m.mu.Unlock()
	if hold != nil {
		hold.restore()
	}
}

// deployNodesBooted reports whether every node in a deploy has loaded the PXE
// image — reached preflight (rank>=1) or terminally failed (won't reboot into
// the picked image, so the flip can be released).
func (m *Manager) deployNodesBooted(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return true
	}
	for _, nd := range d.Nodes {
		if pipelineRank(nd.State) < 1 && nd.State != StateError {
			return false
		}
	}
	return true
}

// EndpointWriter stamps the driver's endpoint into a node's BMC SEL.
type EndpointWriter interface {
	WriteEndpoint(ctx context.Context, n Node, ip [4]byte, port uint16) error
}

// stampEndpoint writes the driver-endpoint SEL record to a node's BMC when an
// advertise address is configured and the gate writer supports it. Best-effort.
func (m *Manager) stampEndpoint(ctx context.Context, n Node) {
	if m.advertiseIP == ([4]byte{}) {
		return
	}
	ew, ok := m.gate.(EndpointWriter)
	if !ok {
		return
	}
	if err := ew.WriteEndpoint(ctx, n, m.advertiseIP, m.advertisePort); err != nil {
		log.Printf("orchestrator: stamp endpoint on %s: %v", n.Hostname, err)
	}
}

// SetGateWriter enables writing the master-done "go" SEL to non-master BMCs
// (nil = disabled).
func (m *Manager) SetGateWriter(g GateWriter) { m.gate = g }

// SetManualGate enables operator-gated, one-node-at-a-time apply release: the
// master applying no longer auto-releases the peers; each is released by hand
// via ReleaseNode after the operator confirms.
func (m *Manager) SetManualGate(b bool) { m.manualGate = b }

// ReleaseNode writes the master-done "go" SEL to a single node's BMC, releasing
// just that node to apply. Used for manual, sequential (one-by-one) reimage.
func (m *Manager) ReleaseNode(clusterID, hostname string) error {
	m.mu.Lock()
	var target Node
	found := false
	if byHost := m.nodes[clusterID]; byHost != nil {
		if n, ok := byHost[hostname]; ok {
			target, found = n, true
		}
	}
	gate := m.gate
	if d := m.deploys[clusterID]; d != nil {
		if nd := d.Nodes[hostname]; nd != nil && nd.State == StateError {
			m.mu.Unlock()
			return fmt.Errorf("node %s was cancelled or failed — deploy the cluster again", hostname)
		}
	}
	if found && gate != nil {
		m.authorizeGatesLocked(clusterID, []Node{target}, gateStageApply)
	}
	stages := m.gateSetLocked(clusterID, hostname)
	if len(stages) == 0 {
		stages = []byte{gateStageApply} // node not in the deploy record; release anyway
	}
	m.mu.Unlock()
	if !found {
		return fmt.Errorf("node %s not in deploy %s", hostname, clusterID)
	}
	if gate == nil {
		return errors.New("no gate writer configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := gate.WriteGate(ctx, target, stages...); err != nil {
		return fmt.Errorf("release %s via SEL go: %w", hostname, err)
	}
	log.Printf("manual release %s: wrote gate stages=%v to %s", hostname, stages, target.BMCAddress)
	return nil
}

// gateSetLocked returns a node's authorized gate stages. Caller must hold m.mu.
func (m *Manager) gateSetLocked(clusterID, hostname string) []byte {
	if d := m.deploys[clusterID]; d != nil {
		if nd := d.Nodes[hostname]; nd != nil {
			return gateBytes(nd.Gates)
		}
	}
	return nil
}

// authorizeGatesLocked records `stage` in each target's gate ledger. Caller
// must hold m.mu; pair it with flushGatesAsync to put the ledger on the BMCs.
func (m *Manager) authorizeGatesLocked(clusterID string, targets []Node, stage byte) {
	d := m.deploys[clusterID]
	if d == nil {
		return
	}
	for _, n := range targets {
		nd := d.Nodes[n.Hostname]
		if nd == nil || nd.State == StateError {
			continue // a cancelled or failed node gets no gate
		}
		if !slices.Contains(nd.Gates, int(stage)) {
			nd.Gates = append(nd.Gates, int(stage))
		}
	}
	m.persistLocked(d)
}

// gateBytes converts a persisted gate ledger to the writer's stage bytes.
func gateBytes(gates []int) []byte {
	out := make([]byte, 0, len(gates))
	for _, g := range gates {
		out = append(out, byte(g))
	}
	return out
}

// flushGatesAsync writes each target's whole authorized set to its BMC in the
// background (best-effort), one call per node. Passing the full set — not just
// the newest stage — is what lets a SEL that lost records heal. Caller must
// hold m.mu; the IPMI work happens off-lock.
func (m *Manager) flushGatesAsync(clusterID string, targets []Node) {
	gate := m.gate
	d := m.deploys[clusterID]
	if gate == nil || d == nil {
		return
	}
	for _, n := range targets {
		nd := d.Nodes[n.Hostname]
		if nd == nil || len(nd.Gates) == 0 || nd.State == StateError {
			continue
		}
		stages := gateBytes(nd.Gates)
		go func(n Node, stages []byte) {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			if !m.gateOwed(d, n.Hostname) {
				return // cancelled or replaced before the write began
			}
			err := gate.WriteGate(ctx, n, stages...)
			m.ackGates(clusterID, n.Hostname, stages, err)
			if !m.gateOwed(d, n.Hostname) {
				// Cancelled during the write: take the record back.
				m.clearGates(clusterID, n, m.stoppedIn(d, n.Hostname))
				return
			}
			if err != nil {
				log.Printf("gate go stages=%v %s: %v", stages, n.Hostname, err)
			} else {
				log.Printf("wrote gate go stages=%v to %s (%s)", stages, n.Hostname, n.BMCAddress)
			}
		}(n, stages)
	}
}

// gateOwed reports whether hostname in run d may still get gate records.
func (m *Manager) gateOwed(d *Deploy, hostname string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deploys[d.ClusterID] == d && m.nodeLiveLocked(d.ClusterID, hostname)
}

// stoppedIn returns the check that hostname is still a stopped node of run d.
func (m *Manager) stoppedIn(d *Deploy, hostname string) func() bool {
	return func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		nd := d.Nodes[hostname]
		return m.deploys[d.ClusterID] == d && nd != nil && nd.State == StateError
	}
}

// clearGates wipes a stopped node's SEL, so an installer that is still running
// finds no go record. Two tries; false if the BMC confirmed neither. owner is
// asked before each try: once the server belongs to someone else, nothing is
// cleared.
func (m *Manager) clearGates(clusterID string, n Node, owner func() bool) bool {
	gate := m.gate
	if gate == nil {
		return true
	}
	who := logSafe(clusterID) + "/" + logSafe(n.Hostname)
	var err error
	for try := 1; try <= 2; try++ {
		if !owner() {
			return true
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err = gate.ClearSEL(ctx, n)
		cancel()
		if err == nil {
			m.logf("gate revoke %s: gate records removed from the BMC", who)
			return true
		}
	}
	m.logf("gate revoke %s: gate records NOT removed from the BMC, a running installer may still go on: %s", who, logSafe(err.Error()))
	return false
}

// gateRevokeNote is the node-message suffix for an unconfirmed gate removal.
const gateRevokeNote = "; the go records could not be removed from the BMC — a running installer may still go on, power the server off"

// revokeGates takes back the gates of run d's stopped nodes, in the background.
// The ledger is emptied by the caller, under the lock.
func (m *Manager) revokeGates(d *Deploy, targets []Node) {
	for _, n := range targets {
		m.wg.Add(1)
		go func(n Node) {
			defer m.wg.Done()
			if m.clearGates(d.ClusterID, n, m.stoppedIn(d, n.Hostname)) {
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.deploys[d.ClusterID] != d {
				return
			}
			if nd := d.Nodes[n.Hostname]; nd != nil && nd.State == StateError {
				nd.Message += gateRevokeNote
				m.persistLocked(d)
			}
		}(n)
	}
}

// writeGosAsync authorizes `stage` for each target and puts their ledgers on
// the BMCs. Caller must hold m.mu.
func (m *Manager) writeGosAsync(clusterID string, targets []Node, stage byte) {
	m.authorizeGatesLocked(clusterID, targets, stage)
	m.flushGatesAsync(clusterID, targets)
}

// reconcileGates re-asserts every node's authorized gate ledger on its BMC, so
// a record lost after it was written (a racing writer's SEL wipe, a BMC reset)
// is put back instead of stranding the node waiting on a gate it already has.
// Already-present stages are a no-op read, so this is cheap.
func (m *Manager) reconcileGates(ctx context.Context, clusterID string) {
	m.mu.Lock()
	gate := m.gate
	d := m.deploys[clusterID]
	byHost := m.nodes[clusterID]
	var targets []Node
	sets := map[string][]byte{}
	if gate != nil && d != nil {
		setReadyDone := m.setReady[clusterID].Ready
		for host, nd := range d.Nodes {
			n, ok := byHost[host]
			if !ok || !gatesAtRisk(nd, setReadyDone) {
				continue
			}
			targets = append(targets, n)
			sets[host] = gateBytes(nd.Gates)
		}
	}
	m.mu.Unlock()

	for _, n := range targets {
		wctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := gate.WriteGate(wctx, n, sets[n.Hostname]...)
		m.ackGates(clusterID, n.Hostname, sets[n.Hostname], err)
		if line := m.gateRecheckNote(clusterID, n.Hostname, sets[n.Hostname], err); line != "" {
			m.logf("%s", line)
		}
		cancel()
	}
}

// gateFailRelog is how often, in rounds, a re-check that keeps failing is
// logged again.
const gateFailRelog = 10

// gateRecheckNote counts a node's re-check result and returns the line to log:
// one when failures start, one every gateFailRelog rounds while they last, one
// when the BMC answers again. "" = nothing to say.
func (m *Manager) gateRecheckNote(clusterID, hostname string, stages []byte, err error) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	who := logSafe(clusterID) + "/" + logSafe(hostname)
	fails := m.gateFails[clusterID][hostname]
	if err == nil {
		if fails == 0 {
			return ""
		}
		delete(m.gateFails[clusterID], hostname)
		return fmt.Sprintf("gate recheck %s: the BMC answered again after %d failed round(s)", who, fails)
	}
	if m.gateFails[clusterID] == nil {
		m.gateFails[clusterID] = map[string]int{}
	}
	fails++
	m.gateFails[clusterID][hostname] = fails
	switch {
	case fails == 1:
		return fmt.Sprintf("gate recheck %s stages=%v: failed, the BMC may be busy; trying again each round: %s", who, stages, logSafe(err.Error()))
	case fails%gateFailRelog == 0:
		return fmt.Sprintf("gate recheck %s stages=%v: failed %d rounds in a row: %s", who, stages, fails, logSafe(err.Error()))
	}
	return ""
}

// gatesAtRisk reports whether a node still has a gate worth re-verifying, so a
// finished deploy stops touching BMCs. A gate is at risk while the node has yet
// to pass the phase it opens, while a write hasn't been confirmed, or — for
// set-ready, authorized only once every node is done — until the master reports
// the cluster finalized.
func gatesAtRisk(nd *NodeDeploy, setReadyDone bool) bool {
	if len(nd.Gates) == 0 || nd.State == StateError {
		return false
	}
	if nd.State != StateDone {
		return true
	}
	for _, g := range nd.Gates {
		if !slices.Contains(nd.GateAck, g) {
			return true
		}
	}
	return slices.Contains(nd.Gates, int(gateStageSetReady)) && !setReadyDone
}

// ackGates records whether the node's authorized gates are confirmed readable
// in its SEL. WriteGate only returns nil once it has read every stage back.
func (m *Manager) ackGates(clusterID, hostname string, stages []byte, err error) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		if err != nil {
			// Keep confirmed stages: a failed re-write does not unwrite a
			// landed record. A stage never confirmed is absent anyway.
			return
		}
		nd.GateAck = make([]int, 0, len(stages))
		for _, s := range stages {
			nd.GateAck = append(nd.GateAck, int(s))
		}
	})
}

// runGateReconciler re-checks the deploy's authorized gates until the deploy
// ends. Gates are the only thing standing between a node and its next phase, so
// a lost record must not be permanent.
func (m *Manager) runGateReconciler(ctx context.Context, clusterID string) {
	t := time.NewTicker(m.cfg.GateRecheck)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.reconcileGates(ctx, clusterID)
		}
	}
}

// gateTargetsLocked resolves the deploy's nodes for a gate write. which is
// "all", "master", or "peers". Caller must hold m.mu.
func (m *Manager) gateTargetsLocked(clusterID, which string) []Node {
	byHost := m.nodes[clusterID]
	d := m.deploys[clusterID]
	if byHost == nil || d == nil {
		return nil
	}
	var out []Node
	for host, n := range byHost {
		switch which {
		case "all":
			out = append(out, n)
		case "master":
			if host == d.Master {
				out = append(out, n)
			}
		case "peers":
			if host != d.Master {
				out = append(out, n)
			}
		}
	}
	return out
}

// HasActiveDeploy reports whether a cluster has a non-terminal deploy running —
// used to resolve which of a multi-assigned machine's clusters is deploying.
func (m *Manager) HasActiveDeploy(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	return d != nil && deployLive(d)
}

// Master returns the master hostname for a running deploy (empty if unknown).
func (m *Manager) Master(clusterID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.deploys[clusterID]; d != nil {
		return d.Master
	}
	return ""
}

// OptOutRepair reports whether this deploy opted out of cluster repair (hidden,
// driver-API only). The agent uses it to drop/clear the persistent opt-out marker.
func (m *Manager) OptOutRepair(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	return d != nil && d.OptOutRepair
}

// SimulateAirgap reports whether this deploy opted into air-gap simulation
// (hidden, driver-API only). The agent uses it to apply the CUBE_AIRGAP block.
func (m *Manager) SimulateAirgap(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	return d != nil && d.SimulateAirgap
}

// Applied records that a node finished applying its (local) snapshot, and
// releases the peers when it is the master — per the deploy record, never the
// agent's claim (its IS_MASTER env can be lost).
func (m *Manager) Applied(clusterID, hostname string) {
	if !m.set(clusterID, hostname, func(nd *NodeDeploy) { nd.State = StateDone }) {
		return // cancelled or failed: no hand-off to the peers
	}
	defer m.maybeAutoSetReady(clusterID) // auto mode: trigger set_ready once all done
	m.releasePeersOnMasterDone(clusterID, hostname)
	m.maybeVerifyCluster(clusterID)
}

// releasePeersOnMasterDone writes the apply "go" to every non-master once the
// master is done — the master-first handoff. Both the in-band applied report
// and the OOB SEL merge call it; re-authorizing a granted stage is a no-op.
func (m *Manager) releasePeersOnMasterDone(clusterID, hostname string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil || d.Master != hostname {
		return
	}
	// A manual deploy holds the peers for the operator's apply-rest step, so
	// honor the deploy's own Manual flag as well as the global gate.
	if m.manualGate || d.Manual {
		log.Printf("master %s applied; manual mode — peers held for operator (apply-rest)", hostname)
		return
	}
	var targets []Node
	for host, n := range m.nodes[clusterID] {
		if host != d.Master {
			targets = append(targets, n)
		}
	}
	m.writeGosAsync(clusterID, targets, gateStageApply)
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

// Start begins (or restarts) a deploy of the given nodes for a cluster.
// master is the hostname whose FTS must finish before other nodes apply.
func (m *Manager) Start(clusterID string, nodes []Node, master string, verifyTargets []string, manual bool, image string, optOutRepair, simulateAirgap bool) (*Deploy, error) {
	if len(nodes) == 0 {
		return nil, errors.New("no nodes to deploy")
	}
	m.mu.Lock()
	if cancel, ok := m.cancels[clusterID]; ok {
		cancel() // stop any prior run
	}
	if r, ok := m.bootResets[clusterID]; ok {
		r.cancel() // this run owns the boot device now
		delete(m.bootResets, clusterID)
	}
	step := 0
	if manual {
		step = StepPreflight
	}
	d := &Deploy{ClusterID: clusterID, StartedAt: nowUTC(), Master: master, VerifyTargets: verifyTargets, Manual: manual, ManualStep: step, OptOutRepair: optOutRepair, SimulateAirgap: simulateAirgap, Nodes: map[string]*NodeDeploy{}}
	byHost := map[string]Node{}
	for _, n := range nodes {
		d.Nodes[n.Hostname] = &NodeDeploy{
			Hostname:  n.Hostname,
			MachineID: n.MachineID,
			State:     StatePending,
			UpdatedAt: nowUTC(),
		}
		byHost[n.Hostname] = n
	}
	m.nodes[clusterID] = byHost
	m.deploys[clusterID] = d
	// Fresh deploy: clear any prior run's set_ready RESULT. SetReadyDone mirrors
	// the persisted set-ready Ready flag on read, so leaving it true shows a
	// stale-green final step on the new run. Keep the operator's input params.
	if in, ok := m.store.LoadSetReady(clusterID); ok && in.Ready {
		in.Ready = false
		in.Message = ""
		m.setReady[clusterID] = in
		if err := m.store.SaveSetReady(clusterID, in); err != nil {
			log.Printf("orchestrator: reset set-ready %s: %v", clusterID, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancels[clusterID] = cancel
	delete(m.gateFails, clusterID)
	m.persistLocked(d)
	m.mu.Unlock()

	// Wipe each node's SEL so a prior deploy's gate/status records can't replay
	// into this run — gates are authoritative over SEL, so a stale "go" would be
	// dangerous. Then capture the post-clear SEL anchor (last record handle) so
	// the OOB observer floors freshness on the log itself, not the BMC clock.
	// Synchronous + bounded so it completes before runNode re-stamps the
	// driver-endpoint record. Best-effort per node.
	if m.gate != nil || m.sel != nil {
		for _, n := range nodes {
			cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
			cleared := false
			if m.gate != nil {
				if err := m.gate.ClearSEL(cctx, n); err != nil {
					log.Printf("deploy start: clear SEL %s: %v", n.Hostname, err)
				} else {
					cleared = true
				}
			}
			// Anchor AFTER the clear: on a clean wipe the log is empty (anchor 0
			// = consider all); if the clear failed, the anchor is the last stale
			// record, so this run's records (written next) still sort after it.
			if m.sel != nil {
				id := m.selAnchor(cctx, n, cleared)
				m.mu.Lock()
				if d2 := m.deploys[clusterID]; d2 != nil {
					if nd := d2.Nodes[n.Hostname]; nd != nil {
						nd.SELAnchor = id
					}
					m.persistLocked(d2)
				}
				m.mu.Unlock()
			}
			ccancel()
		}
	}
	if m.gate != nil {
		// Auto mode never holds: authorize restore + reboot for all nodes and
		// apply for the master up front (peers' apply go is written on master-done,
		// see Applied). Manual mode writes each go on the operator's AdvanceStep.
		if !manual {
			var all, masterN []Node
			for _, n := range nodes {
				all = append(all, n)
				if n.Hostname == master {
					masterN = append(masterN, n)
				}
			}
			// One write per BMC carrying every stage: three concurrent
			// single-stage writers used to contend on one BMC and wipe each
			// other's records, costing the node its restore go.
			m.mu.Lock()
			m.authorizeGatesLocked(clusterID, all, gateStageRestore)
			m.authorizeGatesLocked(clusterID, all, gateStageReboot)
			m.authorizeGatesLocked(clusterID, masterN, gateStageApply)
			if len(masterN) == 0 {
				// The master is not in this run: nothing to wait for.
				m.authorizeGatesLocked(clusterID, all, gateStageApply)
			}
			m.flushGatesAsync(clusterID, all)
			m.mu.Unlock()
		}
	}

	// Repoint the PXE default to the picked image before powering nodes; abort
	// the run if the shared default is locked by another deploy.
	// Deploy arms autoinstall (unattended restore) + driver_server= (phone home)
	// on the booting entry; SEL still overrides routing per node. Stripped on
	// restore, so the shared entry is armed only while this deploy boots.
	deployArm := "autoinstall"
	if url := m.driverURL(); url != "" {
		deployArm += " driver_server=" + url
	}
	if err := m.flipForBoot(ctx, clusterID, image, deployArm, func() bool { return m.deployNodesBooted(clusterID) }); err != nil {
		cancel()
		// Clean up only if this deploy is still the registered one — a concurrent
		// Start for the same cluster may have taken over (and won the lock) in the
		// meantime; deleting then would nuke its valid record. The deploy was
		// persisted above before this lock check, so also remove it from disk
		// (under the lock, atomic with the in-memory check) to avoid a ghost
		// "pending" job when the abort is e.g. the shared PXE default being busy.
		m.mu.Lock()
		if m.deploys[clusterID] == d {
			delete(m.deploys, clusterID)
			delete(m.cancels, clusterID)
			_ = m.store.Delete(clusterID)
		}
		m.mu.Unlock()
		return nil, err
	}

	for i, n := range nodes {
		m.wg.Add(1)
		go func(idx int, n Node) {
			defer m.wg.Done()
			// Stagger power-ons across nodes (respecting cancellation).
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(idx) * m.cfg.PowerStagger):
			}
			m.runNode(ctx, clusterID, n)
		}(i, n)
	}
	if m.sel != nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.pollSEL(ctx, clusterID, nodes)
		}()
	}
	if m.gate != nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.runGateReconciler(ctx, clusterID)
		}()
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runWatchdog(ctx, d)
	}()
	return m.snapshot(clusterID)
}

// selAnchor reads a node's SEL anchor at deploy start. Right after a clear the
// BMC may still be erasing and refuse the read, so it is tried again for a
// bounded time. A read that keeps failing leaves the anchor at 0.
func (m *Manager) selAnchor(ctx context.Context, n Node, cleared bool) uint16 {
	tries := 1
	if cleared {
		tries = m.cfg.AnchorAttempts
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(tries)*m.cfg.AnchorRetryWait+5*time.Second)
		defer cancel()
	}
	var err error
	done := 0
	for done < tries {
		var id uint16
		id, err = m.sel.Anchor(ctx, n)
		done++
		if err == nil {
			return id
		}
		if done == tries {
			break
		}
		select {
		case <-ctx.Done():
			tries = done
		case <-time.After(m.cfg.AnchorRetryWait):
		}
	}
	m.logf("deploy start: SEL anchor %s: not read after %d tries, using 0 (the whole log counts): %s",
		logSafe(n.Hostname), done, logSafe(err.Error()))
	return 0
}

// cancelledMsg starts the message of every node a cancel stopped.
const cancelledMsg = "deploy cancelled by operator"

func (m *Manager) Cancel(clusterID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.cancels[clusterID]; ok {
		cancel()
		delete(m.cancels, clusterID)
	}
	// Reflect the stop in the node states so the UI shows it (cancelling the
	// context alone leaves the last states in place). Non-terminal nodes go to
	// error/cancelled; the PXE-restore watcher then fires (booted() is true once
	// every node is terminal).
	if d := m.deploys[clusterID]; d != nil {
		stopped, late, unsure, resets := 0, 0, 0, 0
		var revoke []Node
		for _, nd := range d.Nodes {
			if nd.State != StateDone && nd.State != StateError {
				// A restore that has started goes on: the installer has read its go.
				nd.StoppedIn, nd.RestoreAfterStop = nd.State, restoreAfterStop(nd.State, nd.Gates)
				nd.ErrCode = ErrCancelled
				switch nd.RestoreAfterStop {
				case RestoreRunning, RestoreFinished:
					late++
					nd.ErrCode = ErrCancelledTooLate
				case RestorePossible:
					unsure++
				default:
					stopped++
				}
				// The gates go too: an installer that already checked in reads
				// them from its BMC and does not ask the driver again.
				if n, ok := m.nodes[clusterID][nd.Hostname]; ok && m.gate != nil && len(nd.Gates) > 0 {
					revoke = append(revoke, n)
				}
				nd.Gates, nd.GateAck = nil, nil
				if bootArmed(nd.State) {
					resets++
					m.wg.Add(1)
					go m.resetBootDisk(d, nd.Hostname)
				}
				nd.State = StateError
				nd.Message = withStopNote(cancelledMsg, nd.RestoreAfterStop)
				nd.UpdatedAt = nowUTC()
			}
		}
		m.persistLocked(d)
		m.revokeGates(d, revoke)
		m.logf("orchestrator: deploy %s cancelled by operator: %d node(s) stopped, %d already restoring or later (not stopped), %d with the go to restore (may not be stopped), setting the boot device back to disk on %d, removing the gate records of %d",
			logSafe(clusterID), stopped, late, unsure, resets, len(revoke))
	}
}

// resetBootDisk sets a cancelled or failed node's boot device back to disk;
// the install boot's network-boot flag is persistent. Best effort: a reset
// that cannot be confirmed is logged and shown on the node.
func (m *Manager) resetBootDisk(d *Deploy, hostname string) {
	defer m.wg.Done()
	id := d.ClusterID
	m.mu.Lock()
	if m.deploys[id] != d {
		m.mu.Unlock()
		return // a newer run owns the node's boot device
	}
	n, ok := m.nodes[id][hostname]
	ctx := m.bootResetCtxLocked(id)
	m.mu.Unlock()
	owner := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.deploys[id] == d && !m.bootTakenLocked(id, n.MachineID)
	}
	err := errNoBMCDetails
	if ok {
		err = m.confirmBootDisk(ctx, id, hostname, n, owner)
	}
	if !m.logBootResetFailure(id, hostname, err) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deploys[id] != d {
		return
	}
	if nd := d.Nodes[hostname]; nd != nil && nd.State == StateError {
		nd.Message += bootResetNote(err)
		m.persistLocked(d)
	}
}

var (
	errNoBMCDetails        = errors.New("BMC details not loaded")
	errBootResetSuperseded = errors.New("a newer deploy or inspect owns the server, or the driver is stopping")
)

// bootResetNote is the node-message suffix for an unconfirmed reset.
func bootResetNote(err error) string {
	return "; boot device could not be confirmed on disk (" + err.Error() + ") — set it on the BMC before the next power-on"
}

// bootTakenLocked reports whether an inspect, or a running deploy of another
// cluster, now drives the machine's boot device.
func (m *Manager) bootTakenLocked(clusterID, machineID string) bool {
	if _, ok := m.inspectNodes[machineID]; ok {
		return true
	}
	for id := range m.cancels {
		if id == clusterID {
			continue
		}
		for _, n := range m.nodes[id] {
			if n.MachineID == machineID {
				return true
			}
		}
	}
	return false
}

// bootResetCtxLocked returns the context a cluster's boot resets run under.
func (m *Manager) bootResetCtxLocked(clusterID string) context.Context {
	if r, ok := m.bootResets[clusterID]; ok {
		return r.ctx
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.bootResets[clusterID] = bootResetScope{ctx: ctx, cancel: cancel}
	return ctx
}

// logBootResetFailure logs how a reset ended and reports whether the node
// should be told (not confirmed, and not superseded).
func (m *Manager) logBootResetFailure(clusterID, hostname string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errBootResetSuperseded):
		log.Printf("orchestrator: boot reset %s/%s: stopped, %s", logSafe(clusterID), logSafe(hostname), logSafe(err.Error()))
		return false
	}
	log.Printf("orchestrator: boot reset %s/%s: boot device not confirmed on disk: %s",
		logSafe(clusterID), logSafe(hostname), logSafe(err.Error()))
	return true
}

// confirmBootDisk writes boot-to-disk, waits past the BMC's 60 s valid-bit
// timeout, and reads the flags back; unless they read disk with the valid bit
// set it writes again, up to BootResetAttempts. It stops when ctx ends or owner() turns false.
func (m *Manager) confirmBootDisk(ctx context.Context, clusterID, hostname string, n Node, owner func() bool) error {
	who := logSafe(clusterID) + "/" + logSafe(hostname)
	total := m.cfg.BootResetAttempts
	var last error
	for i := 1; i <= total; i++ {
		if ctx.Err() != nil || !owner() {
			return errBootResetSuperseded
		}
		wctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		werr := m.exec.SetBootDisk(wctx, n)
		cancel()
		if werr != nil {
			last = werr
			log.Printf("orchestrator: boot reset %s: attempt %d/%d: set boot device to disk failed: %s", who, i, total, logSafe(werr.Error()))
		} else {
			log.Printf("orchestrator: boot reset %s: attempt %d/%d: boot device set to disk, reading back in %s", who, i, total, m.cfg.BootResetVerify)
		}
		select {
		case <-ctx.Done():
			return errBootResetSuperseded
		case <-time.After(m.cfg.BootResetVerify):
		}
		if werr != nil {
			continue
		}
		if !owner() {
			return errBootResetSuperseded
		}
		rctx, cancel := context.WithTimeout(ctx, time.Minute)
		flags, rerr := m.exec.ReadBootFlags(rctx, n)
		cancel()
		switch {
		case rerr != nil:
			last = fmt.Errorf("read-back failed: %w", rerr)
			log.Printf("orchestrator: boot reset %s: attempt %d/%d: read-back failed: %s", who, i, total, logSafe(rerr.Error()))
		case flags.OnDisk():
			log.Printf("orchestrator: boot reset %s: attempt %d/%d: confirmed, BMC reports %s", who, i, total, logSafe(flags.String()))
			return nil
		default:
			// none = used by the BIOS or wiped; valid bit clear = ignored at POST.
			last = fmt.Errorf("BMC reports %s after %d write(s)", flags, i)
			log.Printf("orchestrator: boot reset %s: attempt %d/%d: not confirmed, BMC reports %s", who, i, total, logSafe(flags.String()))
		}
	}
	return last
}

// StopAll cancels every running deploy and waits (bounded) for their background
// goroutines to exit, so nothing writes the deploy store afterward. For graceful
// shutdown and test teardown — without it, a deploy's goroutines can still write
// files while the caller removes the data dir.
func (m *Manager) StopAll() {
	m.mu.Lock()
	for id, cancel := range m.cancels {
		cancel()
		delete(m.cancels, id)
	}
	for id, r := range m.bootResets {
		r.cancel()
		delete(m.bootResets, id)
	}
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second): // don't hang teardown on a stuck goroutine
	}
	m.mu.Lock()
	hooks := append([]func(){}, m.onStop...)
	m.mu.Unlock()
	for _, fn := range hooks {
		fn()
	}
}

// Status returns the current deploy (loading from disk if not in memory).
func (m *Manager) Status(clusterID string) (*Deploy, error) {
	m.mu.Lock()
	_, ok := m.deploys[clusterID]
	m.mu.Unlock()
	if ok {
		return m.snapshot(clusterID)
	}
	// Reloaded from disk (e.g. after a driver restart): the derived fields
	// (progress/phase/lights) are computed, not persisted, so recompute them
	// too — otherwise the UI drops to the legacy 2-light fallback.
	d, err := m.store.Load(clusterID)
	if err != nil {
		return nil, err
	}
	// SetReadyDone is a mirror of the persisted set-ready result; recompute it
	// so a reload (or a deploy marked by a prior process) still greens the final
	// step.
	if in, ok := m.store.LoadSetReady(clusterID); ok {
		d.SetReadyDone = in.Ready
	}
	deriveNodeFields(d)
	m.deriveDeployFields(d)
	return d, nil
}

// deriveNodeFields recomputes each node's presentation-only fields from its
// persisted state.
func deriveNodeFields(d *Deploy) {
	// set-ready cell: active once every node has applied (set_ready is runnable/
	// running) and green only when the master reports set_ready finished.
	allDone := len(d.Nodes) > 0
	for _, nd := range d.Nodes {
		if nd.State != StateDone {
			allDone = false
			break
		}
	}
	setReadyActive := allDone && !d.SetReadyDone
	for host, nd := range d.Nodes {
		nd.Light1, nd.Light2 = nd.lights()
		nd.Phase = nd.phase()
		nd.Progress = nd.progress(host == d.Master, setReadyActive, d.SetReadyDone)
	}
}

// deriveDeployFields recomputes the deploy-level presentation fields (the
// manual Next gate). Must run under the manager lock.
func (m *Manager) deriveDeployFields(d *Deploy) {
	d.CanAdvance = m.canAdvance(d)
	d.Status, d.StatusReason = deployStatus(d)
}

// set mutates a node's deploy record under lock and persists it. A node in
// error is final for its run: fn is not called and set returns false. Only a
// new Start gives the node a new record.
func (m *Manager) set(clusterID, hostname string, fn func(*NodeDeploy)) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return false
	}
	nd := d.Nodes[hostname]
	if nd == nil || nd.State == StateError {
		return false
	}
	prev := nd.State
	fn(nd)
	clearNoCheckinHint(nd)
	nd.UpdatedAt = nowUTC()
	m.persistLocked(d)
	if nd.State == StateError && bootArmed(prev) {
		log.Printf("orchestrator: deploy %s: %s failed (%s) before its disk boot, setting the boot device back to disk",
			logSafe(clusterID), logSafe(hostname), logSafe(string(nd.ErrCode)))
		m.wg.Add(1)
		go m.resetBootDisk(d, hostname)
	}
	if nd.State == StateError && hostname == d.Master {
		m.failPeersLocked(d)
	}
	return true
}

// NodeLive reports whether a node is part of a run that may still go on: its
// cluster has a deploy in memory and the node is not in error. A node that is
// not live gets no appointment, no green light and no gate.
func (m *Manager) NodeLive(clusterID, hostname string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nodeLiveLocked(clusterID, hostname)
}

func (m *Manager) nodeLiveLocked(clusterID, hostname string) bool {
	d := m.deploys[clusterID]
	if d == nil {
		return false
	}
	nd := d.Nodes[hostname]
	return nd != nil && nd.State != StateError
}

func (m *Manager) persistLocked(d *Deploy) {
	if err := m.store.Save(d); err != nil {
		log.Printf("orchestrator: persist %s: %v", d.ClusterID, err)
	}
}

// snapshot returns a deep copy of a cluster's deploy for safe reading.
func (m *Manager) snapshot(clusterID string) (*Deploy, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return nil, ErrNotFound
	}
	b, _ := json.Marshal(d)
	var cp Deploy
	json.Unmarshal(b, &cp)
	deriveNodeFields(&cp)
	m.deriveDeployFields(&cp)
	return &cp, nil
}

func (m *Manager) fail(clusterID, hostname string, code ErrCode, err error) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		if agentDriven(nd.State) {
			return // agent has taken over; don't regress
		}
		nd.State = StateError
		nd.ErrCode = code
		nd.Message = err.Error()
	})
}

// advance moves an orchestrator-driven node forward, but never regresses past
// a state the agent already set (the agent's reports are authoritative).
func (m *Manager) advance(clusterID, hostname string, s State) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		if agentDriven(nd.State) {
			return
		}
		nd.State = s
	})
}

func (m *Manager) state(clusterID, hostname string) State {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.deploys[clusterID]; d != nil {
		if nd := d.Nodes[hostname]; nd != nil {
			return nd.State
		}
	}
	return ""
}

// agentDriven reports whether a state is advanced by the agent (so the
// orchestrator's imaging poll should stop).
func agentDriven(s State) bool {
	switch s {
	case StatePreflighting, StatePreflightOK, StateRestoring, StateRebooting,
		StateCheckedIn, StateWaiting, StateNetPreflight, StateApplying, StateApplied, StateDone, StateError:
		return true
	}
	return false
}

// pollSEL periodically reads each node's out-of-band status from its BMC and
// merges it, so the orchestrator still learns a node reached applied/done even
// if the in-band report is lost (e.g. mgmt moved off the flat L2 after apply).
// Stops when the context is cancelled or every node is terminal.
func (m *Manager) pollSEL(ctx context.Context, clusterID string, nodes []Node) {
	// Ignore SEL records older than this deploy: a previous run's terminal record
	// would otherwise replay into a fresh deploy and complete it instantly. The
	// floor is each node's per-BMC SEL anchor (a record handle captured at deploy
	// start), NOT a timestamp — BMC RTCs are routinely hours off UTC, and a
	// wall-clock floor silently discarded every genuine record on a skewed BMC.
	anchor := map[string]uint16{}
	m.mu.Lock()
	if d := m.deploys[clusterID]; d != nil {
		for host, nd := range d.Nodes {
			anchor[host] = nd.SELAnchor
		}
	}
	m.mu.Unlock()
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		// set_ready runs after every node is terminal and reports its result on
		// the master's BMC, so the poll must outlive "all nodes done".
		waitReady := m.setReadyPending(clusterID)
		master := m.Master(clusterID)
		allTerminal := true
		for _, n := range nodes {
			if !terminal(m.state(clusterID, n.Hostname)) {
				allTerminal = false
			} else if (!waitReady || n.Hostname != master) && !m.restoreOpen(clusterID, n.Hostname) {
				continue // nothing left to learn from this node
			}
			s, err := m.sel.Observe(ctx, n, anchor[n.Hostname])
			if err != nil || s == nil {
				continue
			}
			m.MergeSEL(clusterID, n.Hostname, *s)
		}
		if allTerminal && !waitReady {
			return
		}
	}
}

// setReadyPending reports whether the master's set_ready has been authorized but
// has not resolved yet.
func (m *Manager) setReadyPending(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil || d.SetReadyDone || m.gate == nil {
		return false // no gate writer: set-ready never rode the BMC
	}
	nd := d.Nodes[d.Master]
	return nd != nil && slices.Contains(nd.Gates, int(gateStageSetReady))
}

// runNode drives the orchestrator-side (IPMI + imaging) stages. Post-imaging
// stages are advanced by the agent's checkin/report.
func (m *Manager) runNode(ctx context.Context, clusterID string, n Node) {
	m.advance(clusterID, n.Hostname, StateBMCPreflight)
	if err := m.exec.Preflight(ctx, n); err != nil {
		m.fail(clusterID, n.Hostname, ErrBMCUnreachable, err)
		return
	}
	m.advance(clusterID, n.Hostname, StateSetBootPXE)
	if err := m.exec.SetBootPXE(ctx, n); err != nil {
		m.fail(clusterID, n.Hostname, ErrBMCBootdev, err)
		return
	}
	m.stampEndpoint(ctx, n) // tell the node which driver booted it
	m.advance(clusterID, n.Hostname, StatePowerCycle)
	if err := m.exec.PowerCycle(ctx, n); err != nil {
		m.fail(clusterID, n.Hostname, ErrBMCPower, err)
		return
	}

	// Observe install progress until the media is fully fetched.
	m.advance(clusterID, n.Hostname, StateNetbooting)
	deadline := time.Now().Add(m.cfg.StageTimeout)
	hintAt := time.Now().Add(m.cfg.NoCheckinHint)
	hinted := false
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	sawImaging := false
	for {
		select {
		case <-ctx.Done():
			return // cancelled; leave state as-is
		case <-ticker.C:
		}
		// If the agent has already checked in (or beyond), imaging is done
		// from our perspective — stop polling.
		if s := m.state(clusterID, n.Hostname); agentDriven(s) {
			return
		}
		if time.Now().After(deadline) {
			m.fail(clusterID, n.Hostname, ErrPXETimeout, fmt.Errorf("timed out waiting for install: no check-in from the installer after %s. %s",
				waited(m.cfg.StageTimeout), m.noCheckinAdvice()))
			return
		}
		if !hinted && time.Now().After(hintAt) {
			hinted = true
			m.set(clusterID, n.Hostname, func(nd *NodeDeploy) {
				if !agentDriven(nd.State) {
					nd.Message = noCheckinPrefix + " after " + waited(m.cfg.NoCheckinHint) + ". " + m.noCheckinAdvice()
				}
			})
		}
		stage, err := m.exec.Observe(ctx, n)
		if err != nil {
			continue // transient; keep polling until timeout
		}
		if stage == StageImaging && !sawImaging {
			sawImaging = true
			m.advance(clusterID, n.Hostname, StateImaging)
		}
		if stage == StageDone {
			m.advance(clusterID, n.Hostname, StateImaged)
			return // node now awaits the phone-home agent
		}
	}
}

// noCheckinPrefix starts the message of a node that booted but has not
// checked in; the first check-in clears it.
const noCheckinPrefix = "No check-in from the installer"

// noCheckinAdvice says what to check when the installer does not check in.
func (m *Manager) noCheckinAdvice() string {
	target := "the driver's advertised address"
	if url := m.driverURL(); url != "" {
		target = "the driver at " + url
	}
	return "Check that the server can reach " + target + " (host firewall, port, routing) and that it booted the selected image."
}

// clearNoCheckinHint drops the no-check-in message once the agent reports.
func clearNoCheckinHint(nd *NodeDeploy) {
	if agentDriven(nd.State) && strings.HasPrefix(nd.Message, noCheckinPrefix) {
		nd.Message = ""
	}
}

// waited renders a wait for a message: whole minutes in words.
func waited(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		if d == time.Minute {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", d/time.Minute)
	}
	return d.String()
}

// afterPreflight reports whether a node has left the installer's preflight.
func afterPreflight(s State) bool {
	switch s {
	case StateRestoring, StateRebooting, StateCheckedIn, StateWaiting, StateNetPreflight,
		StateApplying, StateApplied, StateDone:
		return true
	}
	return false
}

// PreflightReport records an installer-phase (pre-restore) validation result
// for a node. On pass the node advances to preflight-ok; otherwise it stays at
// preflighting (still converging) with a diagnostic error code explaining why
// green light 1 is being withheld.
func (m *Manager) PreflightReport(clusterID, hostname string, pf NodePreflight) {
	pf.ReportedAt = nowUTC()
	code := m.preflightCode(pf)
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		nd.InstallerPreflight = &pf
		// Past preflight a report never moves the state back. One exception:
		// a failed report at restoring, which so far only the green light
		// claimed, still shows.
		if afterPreflight(nd.State) && (pf.Passed || nd.State != StateRestoring) {
			return
		}
		if pf.Passed {
			nd.State = StatePreflightOK
			nd.ErrCode = ""
			nd.Message = ""
		} else {
			nd.State = StatePreflighting
			nd.ErrCode = code
		}
	})
}

// PreflightFail marks a node's preflight as terminally failed (e.g. the agent
// gave up after the matrix never converged).
func (m *Manager) PreflightFail(clusterID, hostname string, code ErrCode, msg string) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		nd.State = StateError
		nd.ErrCode = code
		nd.Message = msg
	})
}

// preflightCode returns the diagnostic code for a non-passing preflight result.
func (m *Manager) preflightCode(pf NodePreflight) ErrCode {
	if pf.Passed {
		return ""
	}
	if !pf.CarrierOK {
		return ErrPFCarrier
	}
	if pf.ClockSkewSec > m.cfg.SkewLimitSec || pf.ClockSkewSec < -m.cfg.SkewLimitSec {
		return ErrPFSkew
	}
	for _, r := range pf.Matrix {
		if !r.OK {
			return ErrPFPing
		}
	}
	return ""
}

// PreflightProgress marks a node as actively preflighting (topology up, matrix
// converging) without a terminal result.
func (m *Manager) PreflightProgress(clusterID, hostname string) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		if nd.State == StateNetbooting || nd.State == StateImaged || nd.State == "" {
			nd.State = StatePreflighting
		}
	})
}

// RestoreDone advances a node from restoring to rebooting. The installer reports
// this in-band right before it reboots the freshly-imaged node, so the progress
// strip can show restore-complete (green) and reboot (yellow) distinctly instead
// of a single opaque "restoring".
func (m *Manager) RestoreDone(clusterID, hostname string) {
	if m.restoreDoneAfterStop(clusterID, hostname) {
		return
	}
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		// Advance from anywhere in the preflight-passed → restoring window. The
		// node gates on the restore go via its BMC SEL, so it can reach restore
		// (and finish it) without a second greenlight HTTP round-trip — which
		// leaves the driver's state at PreflightOK. Guarding only on StateRestoring
		// then dropped this report and stranded the node "waiting for the restore
		// gate" even though it had already restored. Never regress a node the
		// agent already pushed past reboot.
		if r := stateRank(nd.State); r >= stateRank(StatePreflightOK) && r < stateRank(StateRebooting) {
			nd.State = StateRebooting
			nd.Message = ""
		}
	})
	// Point the freshly-imaged node at its disk so the post-restore reboot boots
	// the installed OS, not a re-PXE — the install boot armed a persistent
	// Force-PXE (needed by MegaRAC). Best-effort, off the request path.
	m.mu.Lock()
	node, ok := Node{}, false
	if byHost := m.nodes[clusterID]; byHost != nil {
		node, ok = byHost[hostname]
	}
	m.mu.Unlock()
	if ok {
		go func() {
			// Re-assert Force-HDD periodically until the node boots the OS (its
			// agent checks in) or we give up. A single set isn't enough on
			// MegaRAC: the boot-flag "valid" bit expires (~60s) and a slow POST
			// that hasn't consumed it yet falls back to the PXE-first default and
			// re-installs (seen live on the master). Re-stamping keeps it fresh
			// across the ~4-min POST.
			deadline := time.Now().Add(8 * time.Minute)
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				if err := m.exec.SetBootDisk(ctx, node); err != nil {
					log.Printf("orchestrator: set boot-to-disk for %s: %v", hostname, err)
				}
				cancel()
				// Stop once the node is past reboot (OS agent reported in) or on
				// timeout — re-stamping a booted node is pointless.
				if stateRank(m.state(clusterID, hostname)) >= stateRank(StateWaiting) || time.Now().After(deadline) {
					return
				}
				time.Sleep(20 * time.Second)
			}
		}()
	}
}

// Node-message suffixes for a restore that ended on a node already stopped.
const (
	restoreEndedNote   = "; the restore has now finished"
	restoreRanNote     = "; this server was not stopped: its restore ran and has finished, its disks have been overwritten — treat the server as wiped"
	installerWaitsNote = ": the installer is now waiting and will not boot the new system"
	installerGoesNote  = ": the server keeps its go records and goes on to boot the new system"
)

// restoreDoneAfterStop records that the installer of a node the driver had
// stopped at restoring, or with the go to restore, finished its restore. The
// node stays in error; nothing is released. False for any other node.
func (m *Manager) restoreDoneAfterStop(clusterID, hostname string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		// After a driver restart the record is on disk only.
		var err error
		if d, err = m.store.Load(clusterID); err != nil || d.Nodes == nil {
			return false
		}
	}
	nd := d.Nodes[hostname]
	if nd == nil || nd.State != StateError || nd.RestoreAfterStop == "" {
		return false // not stopped, or stopped before it had a go to restore
	}
	if nd.RestoreAfterStop == RestoreFinished {
		return true
	}
	note := restoreEndedNote
	if nd.RestoreAfterStop != RestoreRunning {
		note = restoreRanNote
	}
	if len(nd.Gates) > 0 {
		note += installerGoesNote
	} else {
		note += installerWaitsNote
	}
	if nd.ErrCode == ErrCancelled {
		nd.ErrCode = ErrCancelledTooLate
	}
	nd.RestoreAfterStop = RestoreFinished
	nd.Message += note
	nd.UpdatedAt = nowUTC()
	m.persistLocked(d)
	m.logf("orchestrator: deploy %s: %s finished its restore after it was stopped (%s), the node stays failed",
		logSafe(clusterID), logSafe(hostname), logSafe(string(nd.ErrCode)))
	return true
}

// restoreOpen reports whether a stopped node's restore may still be running.
func (m *Manager) restoreOpen(clusterID, hostname string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return false
	}
	nd := d.Nodes[hostname]
	return nd != nil && nd.State == StateError &&
		(nd.RestoreAfterStop == RestoreRunning || nd.RestoreAfterStop == RestorePossible)
}

// ApplyStarted marks the OS-phase agent up and applying: the reboot completed
// and the snapshot apply is in progress. Moves the node off "rebooting" so the
// UI flips reboot → done and apply → active during the long FTS apply.
func (m *Manager) ApplyStarted(clusterID, hostname string, proceed bool) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		switch nd.State {
		case StateRebooting, StateWaiting, StateCheckedIn:
			if proceed {
				nd.State = StateApplying
			} else {
				// OS-phase agent is up and holding for the operator to authorize
				// the apply (manual mode): reboot is done — cell green — with the
				// apply pending, not "applying".
				nd.State = StateWaiting
			}
		}
	})
}

// WaitForMaster marks a rebooted non-master as holding for the master's apply
// (green light 2) — so the UI shows "wait for master", not "applying", until the
// master's SEL 'go' arrives.
func (m *Manager) WaitForMaster(clusterID, hostname string) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		if nd.State == StateRebooting || nd.State == StateCheckedIn {
			nd.State = StateWaiting
		}
	})
}

// ApplyFailed marks a node's snapshot apply as terminally failed (real failure,
// or did not converge after the bounded two-phase reboots) — the UI shows the
// node errored (apply cell red) instead of hanging on rebooting/applying.
func (m *Manager) ApplyFailed(clusterID, hostname, msg string) {
	m.set(clusterID, hostname, func(nd *NodeDeploy) {
		nd.State = StateError
		nd.ErrCode = ErrApplyFailed
		nd.Message = msg
	})
}

// RekickPreflight asks a parked installer agent to redo its preflight from
// check-in (fresh bundle + snapshot) — used after the operator fixes the
// cluster config. In-place: no PXE reboot. Valid only while the node is still
// in the preflight phase.
func (m *Manager) RekickPreflight(clusterID, hostname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return fmt.Errorf("no active deploy for cluster %s", clusterID)
	}
	nd := d.Nodes[hostname]
	if nd == nil {
		return fmt.Errorf("node %s is not part of this deploy", hostname)
	}
	switch nd.State {
	case StateNetbooting, StatePreflighting, StatePreflightOK:
	default:
		return fmt.Errorf("node %s is %s — past preflight, a re-run needs a re-image", hostname, nd.State)
	}
	nd.RekickSeq++
	if nd.InstallerPreflight != nil {
		nd.InstallerPreflight.Passed = false // re-blocks green light 1 until the re-run passes
	}
	nd.State = StatePreflighting
	nd.Message = "preflight re-run requested"
	nd.UpdatedAt = nowUTC()
	m.persistLocked(d)
	return nil
}

// RekickSeq returns the node's current preflight re-kick sequence (0 if none).
func (m *Manager) RekickSeq(clusterID, hostname string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.deploys[clusterID]; d != nil {
		if nd := d.Nodes[hostname]; nd != nil {
			return nd.RekickSeq
		}
	}
	return 0
}

// GreenLight1 reports whether a node may proceed from preflight to restore.
// It is a whole-cluster barrier: every node has passed its own preflight
// (carrier + ping matrix) AND the fleet clock skew is within the limit. When
// cleared, the node advances to restoring.
func (m *Manager) GreenLight1(clusterID, hostname string) (clear bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return false
	}
	// Manual mode: also hold until the operator advances past the preflight step.
	if d.Manual && d.ManualStep < StepRestore {
		return false
	}
	if !m.nodeLiveLocked(clusterID, hostname) {
		return false // cancelled or failed: never a green light
	}
	clear = m.fabricReadyLocked(d)
	if clear {
		if nd := d.Nodes[hostname]; nd != nil && (nd.State == StatePreflightOK || nd.State == StatePreflighting) {
			// The agent gates on the restore record in its own SEL, not on this
			// HTTP answer. Claiming "restoring" before the record is confirmed
			// readable hides a node that is really still parked in preflight.
			// With no gate writer there is no SEL gate: the agent falls back to
			// this greenlight, so the node advances as before.
			if m.gate == nil || slices.Contains(nd.GateAck, int(gateStageRestore)) {
				nd.State = StateRestoring
				nd.Message = ""
			} else {
				nd.State = StatePreflightOK
				nd.Message = "preflight passed — waiting for the restore gate on the BMC"
			}
			nd.UpdatedAt = nowUTC()
			m.persistLocked(d)
		}
	}
	return clear
}

// RebootProceed gates the installer between restore-done and reboot. In manual
// mode it holds until the operator advances past the restore step; otherwise
// (and in auto mode) it always proceeds.
func (m *Manager) RebootProceed(clusterID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return true
	}
	return !d.Manual || d.ManualStep >= StepReboot
}

// ApplyProceed gates the master's OS-phase snapshot apply. In manual mode it
// holds until the operator advances to the apply-master step. Non-masters are
// gated separately by the master-first SEL 'go'.
func (m *Manager) ApplyProceed(clusterID, hostname string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return true
	}
	if nd := d.Nodes[hostname]; nd != nil && nd.State == StateError {
		return false
	}
	if !d.Manual {
		return true
	}
	if hostname == d.Master {
		return d.ManualStep >= StepApplyMaster
	}
	// Peers proceed once the operator authorizes apply-rest.
	return d.ManualStep >= StepApplyRest
}

// AdvanceStep moves a manual deploy to the next step (operator "Next"). Returns
// the new step. Refuses to advance until the current step's nodes have reached
// its state, so the operator can't click straight through the gates.
func (m *Manager) AdvanceStep(clusterID string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return 0, fmt.Errorf("no active deploy for cluster %s", clusterID)
	}
	if !d.Manual {
		return 0, fmt.Errorf("deploy for cluster %s is not in manual mode", clusterID)
	}
	if deployStopped(d) {
		return d.ManualStep, fmt.Errorf("deploy for cluster %s was cancelled or failed — deploy the cluster again", clusterID)
	}
	if d.ManualStep >= StepSetReady {
		return d.ManualStep, nil
	}
	if !m.canAdvance(d) {
		return d.ManualStep, fmt.Errorf("step %d not complete yet — all nodes must reach it first", d.ManualStep)
	}
	d.ManualStep++
	m.persistLocked(d)
	// Authorize the newly-entered step by writing its gate/go SEL to the right
	// BMCs (OOB). This is the authoritative signal — the agents gate on SEL, not
	// the network. Master-first is preserved: peers' apply go is only written at
	// apply-rest, after the master finished (canAdvance for apply-rest requires
	// the master done).
	switch d.ManualStep {
	case StepRestore:
		m.writeGosAsync(clusterID, m.gateTargetsLocked(clusterID, "all"), gateStageRestore)
	case StepReboot:
		m.writeGosAsync(clusterID, m.gateTargetsLocked(clusterID, "all"), gateStageReboot)
	case StepApplyMaster:
		m.writeGosAsync(clusterID, m.gateTargetsLocked(clusterID, "master"), gateStageApply)
	case StepApplyRest:
		m.writeGosAsync(clusterID, m.gateTargetsLocked(clusterID, "peers"), gateStageApply)
	case StepSetReady:
		m.writeGosAsync(clusterID, m.gateTargetsLocked(clusterID, "master"), gateStageSetReady)
	}
	return d.ManualStep, nil
}

// canAdvance reports whether the current manual step's precondition is met: the
// nodes have reached the state this step gates. Errored nodes (rank 0) block —
// the operator rekicks or cancels rather than advancing past a failure.
func (m *Manager) canAdvance(d *Deploy) bool {
	if !d.Manual || d.ManualStep >= StepSetReady || deployStopped(d) {
		return false
	}
	switch d.ManualStep {
	case StepPreflight: // -> restore: every node passed preflight
		return m.fabricReadyLocked(d)
	case StepRestore: // -> reboot: every node finished restoring
		return allReached(d, 4) // >= rebooting
	case StepReboot: // -> apply-master: every node rebooted + checked in
		return allReached(d, 5) // >= checked-in/waiting
	case StepApplyMaster: // -> apply-rest: the master finished applying
		return !masterInRun(d) || d.Nodes[d.Master].State == StateDone
	case StepApplyRest: // -> set-ready: every node finished applying
		return allReached(d, 7) // all done
	}
	return false
}

// deployLive reports whether a deploy still has a node that is neither done
// nor in error.
func deployLive(d *Deploy) bool {
	for _, nd := range d.Nodes {
		if nd.State != StateDone && nd.State != StateError {
			return true
		}
	}
	return false
}

// deployStopped reports whether a deploy ended with a cancelled or failed
// node: nothing is in progress and at least one node is in error.
func deployStopped(d *Deploy) bool {
	if deployLive(d) {
		return false
	}
	for _, nd := range d.Nodes {
		if nd.State == StateError {
			return true
		}
	}
	return false
}

// allReached reports whether every node's pipeline rank is >= want.
func allReached(d *Deploy, want int) bool {
	for _, nd := range d.Nodes {
		if pipelineRank(nd.State) < want {
			return false
		}
	}
	return true
}

// ManualState returns whether the deploy is manual and its current step.
func (m *Manager) ManualState(clusterID string) (manual bool, step int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d := m.deploys[clusterID]; d != nil {
		return d.Manual, d.ManualStep
	}
	return false, 0
}

// fabricReadyLocked is the green-light-1 barrier predicate.
func (m *Manager) fabricReadyLocked(d *Deploy) bool {
	for _, nd := range d.Nodes {
		pf := nd.InstallerPreflight
		if nd.State == StateError || pf == nil || !pf.Passed || !pf.CarrierOK {
			return false
		}
		if pf.ClockSkewSec > m.cfg.SkewLimitSec || pf.ClockSkewSec < -m.cfg.SkewLimitSec {
			return false
		}
	}
	return true
}

// CheckIn records that a freshly-installed node's agent phoned home and returns
// whether it must hold (green light 2). The preflight barrier already ran
// pre-restore, so this gate is purely master-first: a non-master holds until
// the master reaches done.
func (m *Manager) CheckIn(clusterID, hostname string) (hold bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d := m.deploys[clusterID]
	if d == nil {
		return false
	}
	hold = !applyGateOpenLocked(d, hostname)
	if nd := d.Nodes[hostname]; nd != nil {
		switch nd.State {
		case StateRestoring, StateRebooting, StateNetbooting, StateImaging, StateImaged, StateWaiting, StateCheckedIn:
			if hold {
				nd.State = StateWaiting
			} else {
				nd.State = StateCheckedIn
			}
			clearNoCheckinHint(nd)
			nd.UpdatedAt = nowUTC()
			m.persistLocked(d)
		}
	}
	return hold
}

// Report applies an agent progress report to a node's deploy state. When the
// report brings every node to done, it triggers the Tier-2 whole-cluster
// reachability check.
func (m *Manager) Report(clusterID, hostname string, state State, message string, pf []PreflightResult) {
	ok := m.set(clusterID, hostname, func(nd *NodeDeploy) {
		nd.State = state
		nd.Message = message
		if pf != nil {
			nd.Preflight = pf
		}
	})
	if ok && state == StateDone {
		m.maybeVerifyCluster(clusterID)
	}
}

// maybeVerifyCluster runs the cluster reachability test once — gated on every
// node having reached done.
func (m *Manager) maybeVerifyCluster(clusterID string) {
	m.mu.Lock()
	d := m.deploys[clusterID]
	if d == nil || d.ClusterReady {
		m.mu.Unlock()
		return
	}
	for _, nd := range d.Nodes {
		if nd.State != StateDone {
			m.mu.Unlock()
			return // not all done yet
		}
	}
	targets := append([]string(nil), d.VerifyTargets...)
	m.mu.Unlock()

	go func() {
		var results []PreflightResult
		if m.verifier != nil {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			results = m.verifier.Verify(ctx, targets)
			cancel()
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		d := m.deploys[clusterID]
		if d == nil {
			return
		}
		d.Verify = results
		d.ClusterReady = true
		for _, r := range results {
			if !r.OK {
				d.ClusterReady = false
			}
		}
		m.persistLocked(d)
	}()
}

var _ = terminal // reserved for future stepping guards
