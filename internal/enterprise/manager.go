package enterprise

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bigstack-oss/cube-cos-driver/internal/clusterssh"
)

// Manager orchestrates enterprise install runs, one goroutine per (cluster,module).
type Manager struct {
	store *Store
	dir   *Dir
	dial  func(host, user, pw string) (clusterssh.Client, error)

	mu       sync.Mutex
	installs map[string]*Install
	cancels  map[string]context.CancelFunc
	clients  map[string]clusterssh.Client
	plans    map[string][]plannedStep
	// busy[k] marks a manual Next step mid-execStep; cancelReq[k] records a Cancel
	// that arrived during that step so the in-flight Next finalizes as cancelled.
	busy      map[string]bool
	cancelReq map[string]bool
}

// NewManager returns a Manager persisting to store and reading artifacts from
// the enterprise images folder (dir, runtime-configurable).
func NewManager(store *Store, dir *Dir, dial func(host, user, pw string) (clusterssh.Client, error)) *Manager {
	m := &Manager{
		store:     store,
		dir:       dir,
		dial:      dial,
		installs:  map[string]*Install{},
		cancels:   map[string]context.CancelFunc{},
		clients:   map[string]clusterssh.Client{},
		plans:     map[string][]plannedStep{},
		busy:      map[string]bool{},
		cancelReq: map[string]bool{},
	}
	m.rehydrate()
	materializePortalScript(dir.Get())
	materializeAdvisorScript(dir.Get())
	return m
}

// rehydrate reloads persisted installs into memory on startup. A run persisted
// as "running" has no live goroutine after a restart, so it's marked failed
// (its active step too) — the operator sees the interruption instead of a stale
// "running" or a 404, and can re-run.
func (m *Manager) rehydrate() {
	for _, in := range m.store.List() {
		if in.State == "running" {
			in.State = "error"
			for _, s := range in.Steps {
				if s.State == StepActive {
					s.State = StepError
					if s.Err == "" {
						s.Err = "driver restarted while this step was running"
					}
				}
			}
			_ = m.store.Save(in)
		}
		m.installs[key(in.ClusterID, in.Module)] = in
	}
}

// List returns snapshot copies of every known install, newest first, for the
// dashboard.
func (m *Manager) List() []*Install {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Install, 0, len(m.installs))
	for _, in := range m.installs {
		out = append(out, copyInstall(in))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt > out[j].StartedAt })
	return out
}

func key(clusterID, module string) string { return clusterID + "/" + module }

// StepDurations returns the median observed duration (seconds) per step name
// across all persisted runs, for a data-driven "typical" estimate. Only steps
// that completed (both timestamps set, positive span) count; an in-flight step
// is excluded. Steps with no history are absent so the UI falls back to a
// static default. Aggregated across clusters — more samples, and step cost is
// dominated by artifact size / provisioning, not the specific cluster.
func (m *Manager) StepDurations() map[string]float64 {
	m.mu.Lock()
	byName := map[string][]float64{}
	for _, in := range m.installs {
		for _, s := range in.Steps {
			// Only steps that did the work. A skipped step carries both timestamps
			// and skips fast, which made framework_create's "typical" read ~9s
			// instead of the 40+ min it takes to provision (#75).
			if s.State != StepDone {
				continue
			}
			if s.StartedAt == "" || s.FinishedAt == "" {
				continue
			}
			t0, e0 := time.Parse(time.RFC3339, s.StartedAt)
			t1, e1 := time.Parse(time.RFC3339, s.FinishedAt)
			if e0 != nil || e1 != nil {
				continue
			}
			if d := t1.Sub(t0).Seconds(); d > 0 {
				byName[s.Name] = append(byName[s.Name], d)
			}
		}
	}
	m.mu.Unlock()

	out := map[string]float64{}
	for name, ds := range byName {
		sort.Float64s(ds)
		n := len(ds)
		if n%2 == 1 {
			out[name] = ds[n/2]
		} else {
			out[name] = (ds[n/2-1] + ds[n/2]) / 2
		}
	}
	return out
}

// Start reserves the key, builds the plan, persists the Install, and (unless manual) runs it.
func (m *Manager) Start(clusterID, module, vip, password string, p InstallParams, manual, airgap bool, warnings []string, mf ...*Manifest) (*Install, error) {
	var manifest *Manifest
	if len(mf) > 0 {
		manifest = mf[0]
	}
	return m.StartLab(clusterID, module, vip, password, p, manual, airgap, false, warnings, manifest)
}

// StartLab is Start with the lab-install flag, which preflight honors when it
// enforces the support matrix against the cluster's own version.
func (m *Manager) StartLab(clusterID, module, vip, password string, p InstallParams, manual, airgap, lab bool, warnings []string, manifest *Manifest) (*Install, error) {
	var mfName string
	if manifest != nil {
		mfName = manifest.Name
	}
	return m.launch(clusterID, module, vip, password, p, manual, airgap, lab, warnings, mfName, "install",
		func() []plannedStep { return BuildPlan(module, p, airgap, m.dir.Get(), manifest) })
}

// StartUninstall tears a module down (CMP: helm-uninstall the portal; App-Framework:
// framework_delete, which removes the framework and every app on it). It shares the
// install run machinery — same key, store, progress, and (auto/manual) runner.
func (m *Manager) StartUninstall(clusterID, module, vip, password string, p InstallParams, manual bool) (*Install, error) {
	return m.launch(clusterID, module, vip, password, p, manual, false, false, nil, "", "uninstall",
		func() []plannedStep { return BuildUninstallPlan(module, p, m.dir.Get()) })
}

// launch reserves the (cluster, module) key, dials, builds the plan for the op, and
// starts the runner. Shared by Start (install) and StartUninstall (uninstall).
func (m *Manager) launch(clusterID, module, vip, password string, p InstallParams, manual, airgap, lab bool, warnings []string, manifest, op string, buildPlan func() []plannedStep) (*Install, error) {
	k := key(clusterID, module)

	in := &Install{
		ClusterID:      clusterID,
		Module:         module,
		Op:             op,
		Host:           vip, // the resolved dial target (cluster VIP or ad-hoc VIP)
		StartedAt:      time.Now().UTC().Format(time.RFC3339),
		Manual:         manual,
		SimulateAirgap: airgap,
		Lab:            lab,
		Warnings:       warnings,
		Manifest:       manifest,
		Params:         p,
		Current:        0,
		State:          "running",
	}

	// Reserve the key atomically (check+insert in one critical section) so a concurrent
	// Start is rejected before we release the lock to dial — closes the TOCTOU window.
	m.mu.Lock()
	if ex, ok := m.installs[k]; ok && ex.State == "running" {
		m.mu.Unlock()
		return nil, fmt.Errorf("%s already running for %s/%s", ex.Op, clusterID, module)
	}
	m.installs[k] = in
	m.mu.Unlock()

	client, err := m.dial(vip, "root", password)
	if err != nil {
		m.rollback(k, in, client) // free the reservation so the key is restartable
		return nil, err
	}

	plan := buildPlan()

	steps := make([]*Step, 0, len(plan))
	for _, ps := range plan {
		steps = append(steps, &Step{Name: ps.Name, Title: ps.Title, State: StepPending})
	}

	m.mu.Lock()
	in.Steps = steps
	m.clients[k] = client
	m.plans[k] = plan
	if err := m.store.Save(in); err != nil {
		m.mu.Unlock()
		m.rollback(k, in, client)
		return nil, err
	}
	if !manual {
		ctx, cancel := context.WithCancel(context.Background())
		m.cancels[k] = cancel
		go m.runAll(ctx, cancel, k, in, client, plan)
	}
	m.mu.Unlock()

	return in, nil
}

// Status returns a snapshot copy of the install so callers never race the runner.
func (m *Manager) Status(clusterID, module string) (*Install, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, ok := m.installs[key(clusterID, module)]
	if !ok {
		return nil, false
	}
	return copyInstall(in), true
}

// Next runs the current step of a manual install and advances, cleaning up when terminal.
// It is the single writer of the terminal transition + cleanup for a manual install: a
// concurrent Cancel that arrives mid-step only records cancelReq, and Next honors it here.
func (m *Manager) Next(clusterID, module string) error {
	k := key(clusterID, module)
	m.mu.Lock()
	in := m.installs[k]
	if in == nil {
		m.mu.Unlock()
		return fmt.Errorf("no install for %s/%s", clusterID, module)
	}
	if in.State != "running" { // already terminal (e.g. a non-busy Cancel won the lock)
		m.mu.Unlock()
		return nil
	}
	if !in.Manual { // the auto runner owns the steps
		m.mu.Unlock()
		return fmt.Errorf("%s for %s/%s is not manual; its steps run automatically", in.Op, clusterID, module)
	}
	if m.busy[k] {
		m.mu.Unlock()
		return fmt.Errorf("step already in progress for %s/%s", clusterID, module)
	}
	client := m.clients[k]
	plan := m.plans[k]
	idx := in.Current
	if idx >= len(plan) {
		m.mu.Unlock()
		return nil
	}
	m.busy[k] = true // claim the step; a racing Cancel will only set cancelReq
	m.mu.Unlock()

	err := m.execStep(context.Background(), k, client, in, plan, idx)

	m.mu.Lock()
	delete(m.busy, k)
	cancelled := m.cancelReq[k]
	delete(m.cancelReq, k)
	// Advance/persist only while running and not cancelled; a terminal step already saved.
	if !cancelled && err == nil && in.State == "running" {
		in.Current++
		if in.Current >= len(plan) {
			in.State = "done"
		}
		m.store.Save(in)
	}
	terminal := cancelled || in.State != "running"
	m.mu.Unlock()

	if cancelled {
		m.terminate(k, in, "cancelled") // honor a Cancel requested during this step
	}
	if terminal {
		m.cleanup(k, in, nil, client)
	}
	return err
}

// Cancel stops an in-flight auto run (runAll lands a terminal state and cleans up via its
// own defer). For a manual install there is no cancel func/goroutine: if a Next step is
// in flight, only flag cancelReq and let that Next finalize (never terminate/cleanup here,
// so cleanup runs at most once); otherwise mark cancelled under the lock — which trips the
// running-guard in any later Next — then terminate + clean up. Terminal/unknown = no-op.
func (m *Manager) Cancel(clusterID, module string) {
	k := key(clusterID, module)
	m.mu.Lock()
	if c, ok := m.cancels[k]; ok {
		m.mu.Unlock()
		c()
		return
	}
	in := m.installs[k]
	if in == nil || in.State != "running" {
		m.mu.Unlock()
		return
	}
	if m.busy[k] {
		m.cancelReq[k] = true // in-flight Next owns the terminal transition + cleanup
		m.mu.Unlock()
		return
	}
	in.State = "cancelled" // trip Next's running-guard before releasing the lock
	client := m.clients[k]
	m.mu.Unlock()

	m.terminate(k, in, "cancelled")
	m.cleanup(k, in, nil, client)
}

// runAll executes steps from Current to the end, stopping on error or cancel.
func (m *Manager) runAll(ctx context.Context, cancel context.CancelFunc, k string, in *Install, client clusterssh.Client, plan []plannedStep) {
	defer m.cleanup(k, in, cancel, client) // release resources + prune maps on any exit

	for {
		if ctx.Err() != nil {
			m.terminate(k, in, "cancelled") // single terminal save
			return
		}
		m.mu.Lock()
		idx := in.Current
		m.mu.Unlock()
		if idx >= len(plan) {
			break
		}
		if err := m.execStep(ctx, k, client, in, plan, idx); err != nil {
			return // execStep already persisted the error state
		}
		m.mu.Lock()
		// A terminal step (complete) already persisted "done"; stop without more saves.
		if in.State != "running" {
			m.mu.Unlock()
			return
		}
		in.Current++
		m.store.Save(in)
		m.mu.Unlock()
	}

	// All steps ran (appfw has no complete step): finalize once.
	m.mu.Lock()
	in.State = "done"
	m.store.Save(in)
	m.cascadeAfterUninstall(in)
	m.mu.Unlock()
}

// execStep runs one planned step, updating and persisting the install.
func (m *Manager) execStep(ctx context.Context, k string, client clusterssh.Client, in *Install, plan []plannedStep, idx int) error {
	ps := plan[idx]
	step := in.Steps[idx]

	m.mu.Lock()
	step.State = StepActive
	step.StartedAt = time.Now().UTC().Format(time.RFC3339)
	m.store.Save(in)
	m.mu.Unlock()

	// onLine flushes each line to the step's output live (under the lock) so a
	// polling client sees progress while the step is still running.
	onLine := func(l string) {
		m.mu.Lock()
		step.Output += l + "\n"
		m.mu.Unlock()
	}

	var runErr error
	skipped := false
	switch ps.Kind {
	case "detect":
		runErr = m.preflight(ctx, client, in, plan, onLine)
	case "airgap":
		onLine("Applying air-gap simulation…")
		runErr = client.Run(ctx, ps.Cmd, onLine)
	case "run":
		onLine(step.Title + "…")
		runErr = client.Run(ctx, ps.Cmd, onLine)
	case "scp+run":
		skipped, runErr = scpRun(ctx, client, ps, onLine)
	case "framework":
		skipped, runErr = runFramework(ctx, client, ps, onLine)
	case "complete":
		// finalized below
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// Some CubeCOS commands print an error yet still exit 0 (hex_cli
	// "Invalid arguments."; appctl framework init failures). Treat those output
	// markers as failures for the command steps so a step can't false-succeed.
	if runErr == nil && !skipped && (ps.Kind == "run" || ps.Kind == "scp+run") {
		if marker := cliFailureMarker(step.Output); marker != "" {
			runErr = fmt.Errorf("%s (see output)", marker)
		}
	}
	step.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	if runErr != nil {
		step.State = StepError
		step.Err = runErr.Error()
		// A lost transport is not a failed command. The step has to stop either
		// way -- nothing can read the command's result once the channel is gone
		// -- but an operator told "the command failed" will re-run work that may
		// have succeeded, or is still running on the cluster right now.
		if errors.Is(runErr, clusterssh.ErrConnectionLost) {
			step.Err = runErr.Error() + " -- the command may have finished, or still be running on the cluster; check there before re-running this step"
		}
		in.State = "error"
		// A Cancel mid-step arrives as a context cancellation; record the run as
		// cancelled (matching a between-steps Cancel), not a step failure.
		if ctx.Err() != nil {
			step.Err = "cancelled"
			in.State = "cancelled"
		}
		m.store.Save(in)
		return runErr
	}
	if skipped {
		step.State = StepSkipped
	} else {
		step.State = StepDone
		// Close out the narration so a finished step never reads as still-running
		// (the last streamed line is otherwise a present-continuous "Installing…").
		switch ps.Kind {
		case "airgap", "run", "scp+run", "framework":
			step.Output += "✓ " + step.Title + " — done.\n"
		}
	}
	if ps.Kind == "complete" {
		if in.Op != "uninstall" {
			switch in.Module {
			case ModuleAdvisor:
				in.Portal = advisorBaseURL(in.Params) + "/"
			default:
				in.Portal = "https://" + in.Params.LBIP + "/portal"
			}
		}
		in.State = "done"
	}
	m.store.Save(in)
	m.cascadeAfterUninstall(in)
	return nil
}

// cascadeAfterUninstall drops any module's install record that runs on top of
// the App-Framework (CMP, Advisor, …) when the App-Framework itself is
// removed — framework_delete tears down every app on it, so those records
// would otherwise go stale. Matches on dialed Host so it catches both the
// configured-cluster and ad-hoc-VIP record keys. Caller holds m.mu.
func (m *Manager) cascadeAfterUninstall(in *Install) {
	if in.Op != "uninstall" || in.State != "done" || in.Module != ModuleAppFW {
		return
	}
	for ck, dep := range m.installs {
		if dep.Module == ModuleAppFW {
			continue
		}
		if dep.ClusterID == in.ClusterID || (in.Host != "" && dep.Host == in.Host) {
			delete(m.installs, ck)
			_ = m.store.Delete(dep.ClusterID, dep.Module)
		}
	}
}

// cliFailureMarker returns a human message when the step output contains a
// known CubeCOS failure signature that the command emits while still exiting 0.
func cliFailureMarker(output string) string {
	switch {
	case strings.Contains(output, "Invalid arguments."):
		return "cluster rejected the command (invalid arguments)"
	case strings.Contains(output, "openpgp: key expired"):
		return "app-framework tooling failed: signing key expired on the cluster"
	case strings.Contains(output, "failed to init"):
		return "app-framework failed to initialize on the cluster"
	}
	return ""
}

// warner returns the sink for a check that was skipped or downgraded: the line
// goes to the step output and, once, to the install record's Warnings.
func (m *Manager) warner(in *Install, onLine func(string)) func(string) {
	return func(w string) {
		onLine("⚠ " + w)
		m.mu.Lock()
		defer m.mu.Unlock()
		if !slices.Contains(in.Warnings, w) {
			in.Warnings = append(in.Warnings, w)
			m.store.Save(in)
		}
	}
}

// enforceMatrix gates a cmp/advisor install on the manifest matching the
// cluster's own /etc/version, not the client-named one. With no match the
// matrix is not checked, which is a warning; an Advisor bundle whose signature
// cannot be checked (no manifest, or one with no trust key) is refused unless
// this is a lab install.
func (m *Manager) enforceMatrix(client clusterssh.Client, in *Install, onLine func(string)) error {
	warn := m.warner(in, onLine)
	var mf *Manifest
	ver, err := sshList(client, "cat /etc/version")
	if err != nil || len(ver) == 0 {
		reason := "empty"
		if err != nil {
			reason = err.Error()
		}
		return fmt.Errorf("cannot read the cluster version (/etc/version) to apply the support matrix: %s", reason)
	}
	version, build, commit := ParseVersion(ver[0])
	mf = MatchManifest(LoadManifests(m.dir.Get()), version, build, commit)
	if mf == nil {
		why := fmt.Sprintf("no support-matrix manifest matches this cluster's version (%s)", version)
		if in.Module == ModuleAdvisor {
			msg := "advisor bundle signature not checked: " + why
			if !in.Lab {
				return fmt.Errorf("%s (tick Lab install to override)", msg)
			}
			warn(msg + " (lab install, continuing)")
			return nil
		}
		warn("support matrix not checked: " + why)
		return nil
	}
	if in.Manifest != "" && in.Manifest != mf.Name {
		msg := fmt.Sprintf("requested manifest %q differs from %q, the one matching this cluster", in.Manifest, mf.Name)
		if !in.Lab {
			return fmt.Errorf("%s (tick Lab install to override)", msg)
		}
		warn(msg + " (lab install, continuing)")
	}
	file := in.Params.AppFile
	if in.Module == ModuleAdvisor {
		file = in.Params.AdvisorFile
	}
	note, err := CheckModule(mf, in.Module, file, in.Lab)
	if err != nil {
		return err
	}
	if note != "" {
		warn(note)
	}
	if in.Module == ModuleAdvisor {
		if mf.Trust == nil || mf.Trust.AdvisorReleaseKey == nil {
			msg := "advisor bundle signature not checked: no trusted release key for manifest \"" + mf.Name + "\""
			if !in.Lab {
				return fmt.Errorf("%s (tick Lab install to override)", msg)
			}
			warn(msg + " (lab install, continuing)")
			return nil
		}
		onLine("Verifying the advisor bundle is signed with " + mf.Name + "'s release key…")
		vs, err := VerifyAdvisorBundle(localPath(m.dir.Get(), "advisor", in.Params.AdvisorFile), mf.Trust.AdvisorReleaseKey)
		if err != nil {
			return err
		}
		onLine("  ✓ agent release(s) " + strings.Join(vs, ", ") + " verify")
	}
	return nil
}

// preflight verifies reachability, framework freshness, and artifact presence.
func (m *Manager) preflight(ctx context.Context, client clusterssh.Client, in *Install, plan []plannedStep, onLine func(string)) error {
	for _, w := range in.Warnings {
		onLine("⚠ " + w)
	}
	if (in.Module == ModuleCMP || in.Module == ModuleAdvisor) && in.Op != "uninstall" {
		if err := m.enforceMatrix(client, in, onLine); err != nil {
			return err
		}
	}
	onLine("Checking cluster reachability…")
	if err := client.Run(ctx, "cubectl node exec -p 'hostname'", onLine); err != nil {
		return err
	}

	onLine("Listing existing app frameworks…")
	var fw []string
	collect := func(l string) { fw = append(fw, l); onLine(l) }
	if err := client.Run(ctx, "hex_cli -c app -c framework_list", collect); err != nil {
		return err
	}

	// framework_create is idempotent (skip if active, wait if still provisioning,
	// create if absent), so a present framework is not an error — just note it.
	// When it WILL create fresh, the chosen LB IP must be free: the ingress LB
	// can't get its external FIP if a port already holds that address (e.g. the
	// external network's OVN metadata port squats the range start), which then
	// leaves the framework registry unreachable.
	if !planHasStep(plan, "framework_create") && in.Module != ModuleAppFW && in.Op != "uninstall" {
		// No OS image was given, so nothing here can create the framework:
		// it has to exist already.
		name := in.Params.Framework
		if name == "" {
			name = in.Params.Project
		}
		if name == "" || !listHasName(fw, name) {
			return fmt.Errorf("App-framework %q is not on this cluster — install App-Framework first, or pick an OS image to create it as part of this install", name)
		}
		onLine(fmt.Sprintf("App-framework %q present — installing onto it.", name))
	}

	if planHasStep(plan, "framework_create") {
		name := in.Params.Project
		present := name != "" && listHasName(fw, name)
		if present {
			onLine(fmt.Sprintf("App-framework %q already present — the create step will verify it's active (or wait), not recreate it.", name))
		} else if in.Params.LBIP != "" {
			onLine(fmt.Sprintf("Checking LB IP %s is free…", in.Params.LBIP))
			var taken []string
			probe := fmt.Sprintf(lbIPTakenProbe, in.Params.LBIP)
			if err := client.Run(ctx, probe, func(l string) { taken = append(taken, strings.TrimSpace(l)) }); err == nil {
				for _, l := range taken {
					if l == "taken" {
						return fmt.Errorf("LB IP %s is already in use (a port or floating IP on this cluster holds it, or it answers ARP on the provider network — e.g. another cluster's load balancer) — pick a free address in the external range", in.Params.LBIP)
					}
				}
			}
		}
	}

	// The advisor's own LB IP: well-formed, distinct from the pool, and free
	// unless this advisor already holds it.
	if in.Module == ModuleAdvisor && in.Op != "uninstall" {
		if err := checkAdvisorAddrs(in.Params); err != nil {
			return err
		}
		if addr := in.Params.AdvisorLBIP; addr != "" {
			fw := in.Params.Framework
			if fw == "" {
				fw = in.Params.Project
			}
			var lines []string
			_ = client.Run(ctx, advisorLBAddrProbe(fw), func(l string) { lines = append(lines, l) })
			own, _ := parseOwnLBAddrs(lines)
			if sliceHas(own, addr) {
				onLine(fmt.Sprintf("Advisor LB IP %s is already this advisor's own — not probing it.", addr))
			} else {
				onLine(fmt.Sprintf("Checking Advisor LB IP %s is free…", addr))
				if probeTaken(ctx, client, addr) {
					return fmt.Errorf("Advisor LB IP %s is already in use (a port or floating IP on this cluster holds it, or it answers ARP on the provider network) — pick a free address in the external range", addr)
				}
			}
		}
	}

	// Every console origin address, checked the same way and for the same
	// reason as the framework's LB IP. These are worth failing on early: the
	// addresses become SANs on a certificate issued during the install, so an
	// address that turns out to be taken is not a value to edit afterwards —
	// it means reissuing that certificate.
	//
	// An advisor that is already installed holds these addresses itself: each
	// console origin is a LoadBalancer Service on exactly the pool it was
	// given. Probing those reports the deployment being upgraded as a
	// collision and refuses the upgrade — the same trap the framework check
	// above avoids by skipping a framework that is already present. The
	// Service names carry their own address, so the ones this advisor already
	// owns can be told apart from an address that is new to it.
	var mine []string
	if len(in.Params.AdvisorPool) > 0 {
		_ = client.Run(ctx, advisorConsoleAddrProbe, func(l string) {
			if a := strings.TrimSpace(l); a != "" {
				mine = append(mine, a)
			}
		})
	}
	for _, addr := range in.Params.AdvisorPool {
		if addr == "" {
			continue
		}
		if sliceHas(mine, addr) {
			onLine(fmt.Sprintf("Web-console address %s is already this advisor's own — not probing it.", addr))
			continue
		}
		onLine(fmt.Sprintf("Checking web-console address %s is free…", addr))
		if probeTaken(ctx, client, addr) {
			return fmt.Errorf("web-console address %s is already in use (a port or floating IP on this cluster holds it, or it answers ARP on the provider network) — pick a free address in the external range", addr)
		}
	}

	if in.Module == ModuleAdvisor && in.Op != "uninstall" {
		fw := in.Params.Framework
		if fw == "" {
			fw = in.Params.Project
		}
		onLine("Checking the cluster can host the Advisor's load balancers…")
		if err := checkAmphoraCapacity(ctx, client, fw, in.Params, onLine); err != nil {
			return err
		}
	}

	// Every file the plan will push (images, appctl, the CMP .pigz) must exist
	// and be non-empty — a 0-byte placeholder must fail here, not mid-install.
	onLine("Verifying staged artifacts…")
	for _, ps := range plan {
		if ps.Kind != "scp+run" || ps.LocalPath == "" {
			continue
		}
		name := filepath.Base(ps.LocalPath)
		fi, err := os.Stat(ps.LocalPath)
		if err != nil && ps.Present != "" {
			if client.Run(ctx, ps.Present, func(string) {}) == nil {
				onLine(fmt.Sprintf("  ✓ %s already imported — not needed", name))
				continue
			}
			return fmt.Errorf("missing artifact: %s", name)
		}
		if err != nil && ps.ImageName != "" {
			// The 3.2.0 extpack imports the appfw images into glance on the
			// cluster (hex_cli iaas image import_extpack); no local copy needed then.
			show := "source /etc/admin-openrc.sh && openstack image show " + ps.ImageName
			if client.Run(ctx, show, func(string) {}) == nil {
				onLine(fmt.Sprintf("  ✓ %s already in glance (extpack) — %s not needed", ps.ImageName, name))
				continue
			}
			return fmt.Errorf("missing artifact: %s (stage it, or import the extpack first: hex_cli -c iaas -c image -c import_extpack local <file>)", name)
		}
		if err != nil {
			return fmt.Errorf("missing artifact: %s", name)
		}
		if fi.Size() == 0 {
			return fmt.Errorf("artifact is empty (0 bytes): %s", name)
		}
		// Integrity: if an <artifact>.md5 sidecar is staged, the file must match it.
		// Catches a truncated/corrupt copy here — before it's imported and a broken
		// image silently hangs cluster provisioning for an hour.
		if md5Path := ps.LocalPath + ".md5"; fileExists(md5Path) {
			want, rerr := readMD5Sidecar(md5Path)
			if rerr != nil {
				return fmt.Errorf("cannot read %s.md5: %v", name, rerr)
			}
			onLine(fmt.Sprintf("  checking integrity of %s (%s)…", name, humanSize(fi.Size())))
			got, herr := fileMD5(ps.LocalPath)
			if herr != nil {
				return fmt.Errorf("cannot hash %s: %v", name, herr)
			}
			if !strings.EqualFold(got, want) {
				return fmt.Errorf("artifact %s failed integrity check (md5 %s, expected %s) — the staged file is truncated or corrupt; re-copy it from the source", name, got, want)
			}
			onLine(fmt.Sprintf("  ✓ %s (%s, md5 ok)", name, humanSize(fi.Size())))
			continue
		}
		onLine(fmt.Sprintf("  ✓ %s (%s)", name, humanSize(fi.Size())))
		m.warner(in, onLine)(fmt.Sprintf("integrity of %s not checked: no %s.md5 beside it", name, name))
	}
	onLine("Preflight checks passed.")
	return nil
}

// probeTaken runs lbIPTakenProbe for addr; a failed probe counts as free.
func probeTaken(ctx context.Context, client clusterssh.Client, addr string) bool {
	var out []string
	if err := client.Run(ctx, fmt.Sprintf(lbIPTakenProbe, addr), func(l string) { out = append(out, strings.TrimSpace(l)) }); err != nil {
		return false
	}
	return sliceHas(out, "taken")
}

// checkAdvisorAddrs refuses malformed, duplicate or overlapping advisor
// addresses: the Advisor LB IP, the web-console pool and the framework LB IP.
func checkAdvisorAddrs(p InstallParams) error {
	if p.AdvisorLBIP != "" && net.ParseIP(p.AdvisorLBIP) == nil {
		return fmt.Errorf("Advisor LB IP %q is not an IP address", p.AdvisorLBIP)
	}
	seen := map[string]bool{}
	for _, a := range p.AdvisorPool {
		if a == "" {
			continue
		}
		if net.ParseIP(a) == nil {
			return fmt.Errorf("web-console address %q is not an IP address", a)
		}
		if a == p.AdvisorLBIP {
			return fmt.Errorf("Advisor LB IP %s is also in the web-console pool — the advisor and each console origin need their own address", a)
		}
		if seen[a] {
			return fmt.Errorf("web-console address %s is listed twice — each console origin needs its own address", a)
		}
		seen[a] = true
	}
	if p.LBIP != "" && p.LBIP == p.AdvisorLBIP {
		return fmt.Errorf("Advisor LB IP %s is the app-framework's LB IP — pick a separate free address", p.LBIP)
	}
	if p.LBIP != "" && seen[p.LBIP] {
		return fmt.Errorf("web-console address %s is the app-framework's LB IP — pick a separate free address", p.LBIP)
	}
	return nil
}

// readMD5Sidecar reads the first whitespace-delimited token from an .md5 file
// (handles both "<hash>" and "<hash>  <filename>" forms), lowercased.
func readMD5Sidecar(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return "", fmt.Errorf("empty md5 file")
	}
	return strings.ToLower(f[0]), nil
}

// fileMD5 streams the file to compute its md5 (constant memory).
func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// humanSize formats a byte count as a compact human-readable string.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for x := n / unit; x >= unit; x /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// scpRun imports an image idempotently: skip if it already exists, else push+run.
func scpRun(ctx context.Context, client clusterssh.Client, ps plannedStep, onLine func(string)) (skipped bool, err error) {
	discard := func(string) {}
	file := filepath.Base(ps.LocalPath)
	if ps.ImageName != "" {
		onLine(fmt.Sprintf("Checking if image %q already exists…", ps.ImageName))
		show := "source /etc/admin-openrc.sh && openstack image show " + ps.ImageName
		if showErr := client.Run(ctx, show, discard); showErr == nil {
			onLine(fmt.Sprintf("Image %q already exists — skipping import.", ps.ImageName))
			return true, nil
		}
		onLine(fmt.Sprintf("Image %q not found — importing.", ps.ImageName))
	}
	if ps.Present != "" {
		onLine(fmt.Sprintf("Checking whether %s is already imported…", file))
		if client.Run(ctx, ps.Present, discard) == nil {
			onLine(fmt.Sprintf("Everything %s carries is already on the cluster — skipping.", file))
			return true, nil
		}
	}
	// Skip the (potentially large) upload if the same file is already staged on
	// the cluster from a prior run — a size match guards against partial uploads.
	remote := ps.RemotePath + "/" + file
	if fi, statErr := os.Stat(ps.LocalPath); statErr == nil &&
		remoteFileSize(ctx, client, remote) == fi.Size() {
		onLine(fmt.Sprintf("%s already staged on the cluster — skipping upload.", file))
	} else {
		onLine(fmt.Sprintf("Uploading %s to %s…", file, ps.RemotePath))
		if err := client.Push(ctx, ps.LocalPath, ps.RemotePath); err != nil {
			return false, err
		}
	}
	// "Importing" only fits the glance image steps; a plain binary/package push
	// (appctl, the CMP .pigz) is an install, not an import.
	verb := "Importing"
	if ps.ImageName == "" {
		verb = "Installing"
	}
	onLine(fmt.Sprintf("%s %s…", verb, file))
	if err := client.Run(ctx, ps.Cmd, onLine); err != nil {
		return false, err
	}
	if ps.Present != "" {
		if client.Run(ctx, ps.Present, discard) != nil {
			return false, fmt.Errorf("import of %s finished but its images are not all on the cluster (check the command output)", file)
		}
		onLine(fmt.Sprintf("%s imported and confirmed.", file))
	}
	// Don't trust the CLI exit code — confirm the image actually landed in
	// glance (the import CLI can print an error yet exit 0).
	if ps.ImageName != "" {
		onLine(fmt.Sprintf("Verifying image %q was created…", ps.ImageName))
		verify := "source /etc/admin-openrc.sh && openstack image show " + ps.ImageName
		if vErr := client.Run(ctx, verify, discard); vErr != nil {
			return false, fmt.Errorf("import finished but image %q was not created (check the command output)", ps.ImageName)
		}
		onLine(fmt.Sprintf("Image %q confirmed.", ps.ImageName))
	}
	return false, nil
}

// remoteFileSize returns the byte size of a remote file, or -1 when absent.
func remoteFileSize(ctx context.Context, client clusterssh.Client, path string) int64 {
	var out []string
	cmd := fmt.Sprintf("stat -c %%s %q 2>/dev/null || true", path)
	client.Run(ctx, cmd, func(l string) {
		if s := strings.TrimSpace(l); s != "" {
			out = append(out, s)
		}
	})
	if len(out) == 0 {
		return -1
	}
	n, err := strconv.ParseInt(out[0], 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// Heavy app-framework provisioning (Keystone project + networks + an RKE2 VM
// cluster) can take a long time; poll its status until active. Vars (not consts)
// so tests can shorten them.
var (
	frameworkReadyTimeout = time.Hour
	frameworkPollInterval = 30 * time.Second
	// A freshly-created framework registers in appctl's list within this window
	// (before the long VM-provisioning wait). If it never registers, the create
	// failed silently — fail fast instead of polling to frameworkReadyTimeout.
	frameworkRegisterGrace = 2 * time.Minute
	// After a framework becomes active its ingress Octavia LB + Harbor still take
	// minutes to serve, so the registry probe retries over this window before
	// failing (a single shot false-fails a just-created framework).
	registryReadyTimeout = 5 * time.Minute
	registryPollInterval = 15 * time.Second
)

// frameworkStates classifies the STATUS column of `framework_list` (which is the
// Rancher cluster STATE): "ready" is usable, "error" is terminal-bad, "" (any
// other known token) is still working.
var frameworkStates = map[string]string{
	"active":       "ready",
	"updating":     "working",
	"provisioning": "working",
	"creating":     "working",
	"reconciling":  "working",
	"pending":      "working",
	"waiting":      "working",
	"error":        "error",
	"failed":       "error",
	"unavailable":  "error",
	"removing":     "error",
}

// frameworkStatus runs framework_list and returns the STATUS token for name and
// whether name is present. Column layout varies (PROVIDER may be blank), so it
// scans the name's row for the first known status token.
func frameworkStatus(ctx context.Context, client clusterssh.Client, name string) (status string, found bool) {
	var lines []string
	client.Run(ctx, "hex_cli -c app -c framework_list", func(l string) { lines = append(lines, l) })
	for _, l := range lines {
		fields := strings.Fields(l)
		named := false
		for _, f := range fields {
			if f == name {
				named = true
				break
			}
		}
		if !named {
			continue
		}
		for _, f := range fields {
			if _, ok := frameworkStates[strings.ToLower(f)]; ok {
				return strings.ToLower(f), true
			}
		}
		return "", true // row present but no recognised status token
	}
	return "", false
}

const frameworkKubectl = "KUBECONFIG=/etc/rancher/k3s/k3s.yaml kubectl"

// frameworkProgress returns a short human summary of the framework's RKE2 node
// provisioning (CAPI machine phases + a representative blocking message), so the
// poll narration reports *what* it's waiting on instead of a bare "waiting". It's
// best-effort: any query failure yields "" and the caller just omits it.
func frameworkProgress(ctx context.Context, client clusterssh.Client, name, lbip string) string {
	var phases []string
	client.Run(ctx, fmt.Sprintf("%s get machines.cluster.x-k8s.io -A -l cluster.x-k8s.io/cluster-name=%s --no-headers -o custom-columns=P:.status.phase 2>/dev/null", frameworkKubectl, name),
		func(l string) {
			if s := strings.TrimSpace(l); s != "" && s != "<none>" {
				phases = append(phases, s)
			}
		})
	if len(phases) == 0 {
		return ""
	}
	counts := map[string]int{}
	running := 0
	for _, p := range phases {
		counts[p]++
		if p == "Running" {
			running++
		}
	}
	parts := []string{fmt.Sprintf("nodes %d/%d ready", running, len(phases))}
	var pb []string
	for p, c := range counts {
		if p != "Running" {
			pb = append(pb, fmt.Sprintf("%d %s", c, p))
		}
	}
	sort.Strings(pb)
	if len(pb) > 0 {
		parts = append(parts, strings.Join(pb, ", "))
	}
	// A representative blocking message from the first not-ready machine's
	// conditions (the useful one — "waiting for agent to check in" — is often
	// status Unknown, so take all non-empty messages, not just status==False).
	jp := `-o jsonpath='{range .items[0].status.conditions[*]}{.message}{"\n"}{end}'`
	msgCmd := fmt.Sprintf("%s get machines.cluster.x-k8s.io -A -l cluster.x-k8s.io/cluster-name=%s %s 2>/dev/null", frameworkKubectl, name, jp)
	var msg []string
	client.Run(ctx, msgCmd, func(l string) {
		if s := strings.TrimSpace(l); s != "" {
			msg = append(msg, s)
		}
	})
	out := strings.Join(parts, "; ")
	if len(msg) > 0 {
		out += " — " + msg[len(msg)-1] // most recent/most specific
	}
	// Once every node is Running, CAPI phases stop changing while appctl still has
	// minutes of work left (charts, ingress LB, Harbor). Reporting only node
	// phases then leaves the dialog on an unchanging "nodes 4/4 ready" that reads
	// as stalled, so add what is actually pending.
	if running == len(phases) {
		if post := frameworkPostNodeProgress(ctx, client, name, lbip); post != "" {
			out += "; " + post
		}
	}
	return out
}

// frameworkPostNodeProgress describes the phase after the nodes are up: ingress
// LB, Harbor, and any pod still pending. Best effort, but an unavailable answer
// is reported rather than omitted -- silence is what this replaces.
func frameworkPostNodeProgress(ctx context.Context, client clusterssh.Client, name, lbip string) string {
	var parts []string
	var lb []string
	client.Run(ctx, fmt.Sprintf("source /etc/admin-openrc.sh && openstack loadbalancer list --name %s -f value -c provisioning_status 2>/dev/null", ingressLBName(name)),
		func(l string) {
			if s := strings.TrimSpace(l); s != "" {
				lb = append(lb, s)
			}
		})
	switch {
	case len(lb) > 0:
		parts = append(parts, "ingress LB "+lb[0])
	default:
		parts = append(parts, "ingress LB not created yet")
	}
	if lbip != "" {
		parts = append(parts, "registry HTTP "+registryProbe(ctx, client, name, lbip))
	}
	// Named pods: where a missing offline image shows up (ImagePullBackOff),
	// otherwise invisible until the step times out an hour later.
	var pending []string
	client.Run(ctx, "KUBECONFIG=/opt/appfw/kubeconfig kubectl get pods -A --no-headers 2>/dev/null | grep -viE 'running|completed' | awk '{print $2\"=\"$4}' | head -3",
		func(l string) {
			if s := strings.TrimSpace(l); s != "" {
				pending = append(pending, s)
			}
		})
	if len(pending) > 0 {
		parts = append(parts, "pods pending: "+strings.Join(pending, ", "))
	}
	return strings.Join(parts, "; ")
}

// ingressLBName is the Octavia LB name appctl gives the framework's ingress
// service (kube_service_<framework>_kube-system_ingress-lb).
func ingressLBName(name string) string {
	return "kube_service_" + name + "_kube-system_ingress-lb"
}

// registryProbe returns the HTTP status the framework's Harbor answers through
// its ingress LB, as a string ("200", "000" when nothing answers). Shared by the
// poll narration and verifyFrameworkRegistry so the two cannot drift.
func registryProbe(ctx context.Context, client clusterssh.Client, name, lbip string) string {
	host := name + ".registry.cubecos.com"
	cmd := fmt.Sprintf("curl -sk -o /dev/null -w '%%{http_code}' --resolve %s:443:%s --max-time 15 https://%s/api/v2.0/systeminfo 2>/dev/null",
		host, lbip, host)
	var out []string
	client.Run(ctx, cmd, func(l string) { out = append(out, strings.TrimSpace(l)) })
	return strings.Join(out, "")
}

// ensureAmphoraTag guarantees the octavia amphora image carries the "amphora"
// tag that Octavia requires (amp_image_tag=amphora) — without it the ingress
// load balancer can't spawn an amphora and stays in ERROR.
func ensureAmphoraTag(ctx context.Context, client clusterssh.Client, onLine func(string)) error {
	var out []string
	client.Run(ctx, "source /etc/admin-openrc.sh && openstack image show amphora-x64-haproxy -f value -c tags 2>/dev/null",
		func(l string) { out = append(out, l) })
	if strings.Contains(strings.Join(out, " "), "amphora") {
		return nil
	}
	onLine("Amphora image is missing the 'amphora' tag Octavia requires — tagging it…")
	return client.Run(ctx, "source /etc/admin-openrc.sh && openstack image set --tag amphora amphora-x64-haproxy", onLine)
}

// verifyFrameworkRegistry confirms the framework's in-cluster Harbor registry is
// reachable through its ingress LB. If it isn't, appctl's registry setup (the
// registry-details secret) didn't complete — which silently breaks app_register
// image refs. Failing here surfaces the real cause instead of a broken deploy.
func verifyFrameworkRegistry(ctx context.Context, client clusterssh.Client, name, lbip string, onLine func(string)) error {
	if lbip == "" {
		return nil // can't verify without the ingress LB IP
	}
	host := name + ".registry.cubecos.com"
	onLine("Verifying the app-framework registry (Harbor) is reachable…")
	cmd := fmt.Sprintf("curl -sk -o /dev/null -w '%%{http_code}' --resolve %s:443:%s --max-time 15 https://%s/api/v2.0/systeminfo 2>/dev/null",
		host, lbip, host)
	// A just-created framework's ingress LB + Harbor take minutes to serve, so
	// retry over registryReadyTimeout before failing rather than one-shotting it.
	start := time.Now()
	var code string
	for {
		var out []string
		client.Run(ctx, cmd, func(l string) { out = append(out, strings.TrimSpace(l)) })
		code = strings.Join(out, "")
		if code == "200" {
			onLine("App-framework registry reachable.")
			return nil
		}
		if time.Since(start) >= registryReadyTimeout {
			break
		}
		onLine(fmt.Sprintf("Registry not serving yet (HTTP %q) — ingress LB + Harbor still starting; retrying…", code))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(registryPollInterval):
		}
	}
	return fmt.Errorf("app-framework registry (Harbor at %s → %s:443) not reachable after %s (last HTTP %q); appctl's registry setup did not complete, so app_register will produce broken image refs — check the ingress Octavia LB (openstack loadbalancer list) and the amphora image tag", host, lbip, registryReadyTimeout, code)
}

// runFramework creates the app-framework if absent, then polls until its Rancher
// cluster reaches "active" — mirroring CubeCOS's own app_framework_deploy wait
// loop. It's idempotent: an already-active framework is skipped; an existing but
// not-yet-active one is waited on rather than recreated. skipped=true means the
// framework was already active (no work done).
func runFramework(ctx context.Context, client clusterssh.Client, ps plannedStep, onLine func(string)) (skipped bool, err error) {
	name := ps.Framework
	// Octavia needs the amphora image tagged (amp_image_tag=amphora) to spawn the
	// ingress load balancer; an untagged image leaves the LB stuck in ERROR, which
	// silently breaks the framework's registry setup. Ensure the tag up front.
	if err := ensureAmphoraTag(ctx, client, onLine); err != nil {
		return false, err
	}
	st, found := frameworkStatus(ctx, client, name)
	justCreated := false
	switch {
	case found && st == "active":
		onLine(fmt.Sprintf("App-framework %q is already active — skipping creation.", name))
		return true, verifyFrameworkRegistry(ctx, client, name, ps.LBIP, onLine)
	case found:
		onLine(fmt.Sprintf("App-framework %q already exists (state: %s) — not recreating; waiting for it to become active.", name, statusLabel(st)))
	default:
		justCreated = true
		onLine(fmt.Sprintf("Creating app-framework %q (this provisions an RKE2 cluster and can take many minutes)…", name))
		// hex_cli framework_create blocks silently until the framework is active, so
		// stream node progress in the background until it returns (else the step
		// looks stalled for many minutes).
		progressCtx, stopProgress := context.WithCancel(ctx)
		go func() {
			t := time.NewTicker(frameworkPollInterval)
			defer t.Stop()
			for {
				select {
				case <-progressCtx.Done():
					return
				case <-t.C:
					if p := frameworkProgress(progressCtx, client, name, ps.LBIP); p != "" {
						onLine("Provisioning app-framework — " + p + "…")
					}
				}
			}
		}()
		var out []string
		tee := func(l string) { out = append(out, l); onLine(l) }
		runErr := client.Run(ctx, ps.Cmd, tee)
		stopProgress()
		if runErr != nil {
			return false, runErr
		}
		if marker := cliFailureMarker(strings.Join(out, "\n")); marker != "" {
			return false, fmt.Errorf("%s (see output)", marker)
		}
	}

	// Poll until active / error / timeout.
	start := time.Now()
	everFound := found
	for {
		st, found := frameworkStatus(ctx, client, name)
		if found {
			everFound = true
		}
		switch {
		case found && st == "active":
			onLine(fmt.Sprintf("App-framework %q is active.", name))
			return false, verifyFrameworkRegistry(ctx, client, name, ps.LBIP, onLine)
		case found && frameworkStates[st] == "error":
			return false, fmt.Errorf("app-framework %q entered state %q — check `hex_cli -c app -c framework_list` and the Rancher cluster", name, st)
		}
		elapsed := time.Since(start)
		// framework_create ran but nothing ever registered: it failed silently
		// (e.g. hex_cli swallowed appctl's non-zero exit — a leftover project 409).
		// Surface the appctl error now instead of polling to frameworkReadyTimeout.
		if justCreated && !everFound && elapsed >= frameworkRegisterGrace {
			return false, fmt.Errorf("app-framework %q was not created: framework_create returned but the framework never registered within %s — it failed silently. Last appctl error: %s",
				name, frameworkRegisterGrace, appctlLastError(ctx, client))
		}
		progress := frameworkProgress(ctx, client, name, ps.LBIP)
		if elapsed >= frameworkReadyTimeout {
			detail := ""
			if progress != "" {
				detail = " [" + progress + "]"
			}
			return false, fmt.Errorf("WARNING: app-framework %q not active after %s (last state: %s)%s; provisioning may still be in progress — verify with `hex_cli -c app -c framework_list` and inspect the RKE2 nodes (kubectl get machines -A), then re-run to resume or delete the framework to start over",
				name, frameworkReadyTimeout, statusLabel(st), detail)
		}
		line := fmt.Sprintf("Waiting for app-framework %q to become active — state: %s, %s elapsed", name, statusLabel(st), elapsed.Round(time.Second))
		if progress != "" {
			line += "; " + progress
		}
		onLine(line + "…")
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(frameworkPollInterval):
		}
	}
}

// appctlLastError returns the most recent error line(s) from the appctl log so
// a silently-swallowed framework_create failure (e.g. a leftover-project 409)
// is surfaced to the operator instead of an opaque timeout.
func appctlLastError(ctx context.Context, client clusterssh.Client) string {
	var lines []string
	cmd := `grep -aiE 'erro|error|failed|conflict|[0-9]{3} instead' /var/log/appctl/appctl.log 2>/dev/null | sed 's/\x1b\[[0-9;]*m//g' | tail -n 2`
	_ = client.Run(ctx, cmd, func(l string) {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	})
	if len(lines) == 0 {
		return "(see /var/log/appctl/appctl.log on the cluster)"
	}
	return strings.Join(lines, " | ")
}

// statusLabel renders a framework status token for narration ("unknown" when
// the framework has dropped out of the list mid-provision).
func statusLabel(st string) string {
	if st == "" {
		return "unknown"
	}
	return st
}

// rollback frees a reservation (before the runner owns the key) so the key is restartable.
func (m *Manager) rollback(k string, in *Install, client clusterssh.Client) {
	m.mu.Lock()
	if m.installs[k] == in {
		delete(m.installs, k)
		delete(m.clients, k)
		delete(m.plans, k)
	}
	m.mu.Unlock()
	if client != nil {
		client.Close()
	}
}

// terminate lands a persisted terminal state (e.g. cancelled) and flags any active step.
func (m *Manager) terminate(k string, in *Install, state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in.State = state
	for _, s := range in.Steps {
		if s.State == StepActive {
			s.State = StepError
			s.Err = state
		}
	}
	m.store.Save(in)
}

// cleanup closes THIS run's client and, only if a restart hasn't replaced it, releases
// its cancel func and prunes runtime maps — mirrors rollback's pointer-identity guard.
func (m *Manager) cleanup(k string, in *Install, cancel context.CancelFunc, client clusterssh.Client) {
	if cancel != nil {
		cancel() // release our own context regardless of map ownership
	}
	// The provider key file lives only for the run.
	if f := in.Params.AdvisorProviderKeyFile; f != "" {
		os.Remove(f)
	}
	m.mu.Lock()
	if m.installs[k] == in {
		delete(m.cancels, k)
		delete(m.clients, k)
		delete(m.plans, k)
		delete(m.busy, k)
		delete(m.cancelReq, k)
	}
	m.mu.Unlock()
	if client != nil {
		client.Close()
	}
}

func copyInstall(in *Install) *Install {
	c := *in
	c.Steps = make([]*Step, len(in.Steps))
	for i, s := range in.Steps {
		sc := *s
		c.Steps[i] = &sc
	}
	return &c
}

func planHasStep(plan []plannedStep, name string) bool {
	for _, ps := range plan {
		if ps.Name == name {
			return true
		}
	}
	return false
}

func listHasName(lines []string, name string) bool {
	for _, l := range lines {
		for _, f := range strings.Fields(l) {
			if f == name {
				return true
			}
		}
	}
	return false
}

func sliceHas(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// ClusterQuery is the live cluster info used to populate the install form.
type ClusterQuery struct {
	Projects         []string
	Networks         []string
	AirgapSupported  bool
	SuggestedLBIP    string
	SuggestedStorage string   // default cinder volume type, for image import
	Version          string   // CubeCOS version from /etc/version, e.g. "3.1.0"
	Manifest         string   // auto-matched manifest name ("" if none)
	ManifestOSImage  string   // the matched manifest's appfw.osImage, for extpack installs
	Manifests        []string // available manifest names, for the version picker
	// SuggestedAdvisorLBIP is the advisor's own service IP: its current one
	// on an upgrade, else a free address.
	SuggestedAdvisorLBIP string
	// SuggestedAdvisorPool is the web console's origin addresses, one per
	// origin. Fewer than advisorPoolSize-1 means the subnet could not supply them.
	SuggestedAdvisorPool []string
}

// advisorPoolSize is how many free addresses the advisor install is offered:
// its own service IP, plus one per web-console origin install-advisor.sh
// wires (the app-framework ingress carrying CMP and its Keycloak, and the
// node's own dashboard). No spares: the script wires only those origins and
// certifies only wired addresses, so a spare would be unused.
const advisorPoolSize = 3

// lbIPPoolProbe returns up to N FREE IPs in the "public" network's allocation
// pool, newline-separated and fewer than asked for if the pool cannot supply
// them (the caller decides whether that is fatal).
//
// The advisor needs more than one. Its web console proxies a browser to the
// cluster's own web UIs, and in the offline deployment model -- where no DNS
// can be assumed -- each of those is a pinned IP address rather than a name.
// That is forced, not preferred: browsers separate cookie jars by host and by
// nothing else (RFC 6265 ignores port), and a path-based scheme needs URL
// rewriting that breaks the OIDC flow.
// Not the pool start: neutron/OVN grabs the first pool address for the network's
// metadata port on a freshly-created external network, so a range-start default
// collides with it and the framework's ingress LB never gets its external FIP.
// Skipping every IP already held by a port on the network (metadata, router
// gateway, existing FIPs) gives a default that actually works.
//
// Neutron only knows this cluster's ports, so on a shared provider network an
// address serving another cluster looks free. Candidates are ARP-probed too:
// an amphora answers neither ICMP nor, unless listening, TCP.
const lbIPPoolProbe = `source /etc/admin-openrc.sh && sub=$(openstack subnet list --network public -f value -c ID | head -1) && [ -n "$sub" ] && python3 -c '
import json,subprocess,ipaddress,re,sys
from concurrent.futures import ThreadPoolExecutor
sub=sys.argv[1]
subj=json.loads(subprocess.check_output(["openstack","subnet","show",sub,"-f","json"]))
pools=subj.get("allocation_pools") or []
portj=json.loads(subprocess.check_output(["openstack","port","list","--network","public","-f","json"]))
used=set(re.findall(r"\d+\.\d+\.\d+\.\d+", json.dumps(portj)))
def live(ip):
    try:
        out=subprocess.check_output(["ip","-o","route","get",ip],text=True)
    except Exception:
        return False
    m=re.search(r" dev (\S+)", out)
    if not m:
        return False
    return subprocess.call(["arping","-c2","-w2","-I",m.group(1),ip],stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)==0
cands=[]
for p in pools:
    a=int(ipaddress.ip_address(p["start"])); b=int(ipaddress.ip_address(p["end"]))
    for i in range(a,b+1):
        ip=str(ipaddress.ip_address(i))
        if ip not in used:
            cands.append(ip)
        if len(cands)>=64:
            break
    if len(cands)>=64:
        break
want=int(sys.argv[2]) if len(sys.argv)>2 else 1
found=[]
with ThreadPoolExecutor(max_workers=32) as ex:
    for ip,busy in zip(cands,ex.map(live,cands)):
        if not busy:
            found.append(ip)
            if len(found)>=want:
                break
for ip in found:
    print(ip)
' "$sub" "%d"`

// lbIPTakenProbe (preflight backstop) prints "taken" if the chosen LB IP is
// held by a port or floating IP on this cluster, or answers ARP — the latter
// catches an address held by another cluster on a shared provider network.
const lbIPTakenProbe = `source /etc/admin-openrc.sh && addr=%s && { openstack port list --fixed-ip ip-address="$addr" -f value -c id 2>/dev/null; openstack floating ip list --floating-ip-address "$addr" -f value -c id 2>/dev/null; } | grep -q . && echo taken || { dev=$(ip -o route get "$addr" 2>/dev/null | sed -n "s/.* dev \([^ ]*\).*/\1/p"); [ -n "$dev" ] && arping -c2 -w2 -I "$dev" "$addr" >/dev/null 2>&1 && echo taken || echo free; }`

// advisorConsoleAddrProbe lists the addresses this advisor's console origins
// already hold. The chart names each origin Service cube-advisor-web-<address
// with dots folded to dashes>, and Octavia names the load balancer after the
// Service, so the addresses can be read back from the names without asking
// Kubernetes for anything.
const advisorConsoleAddrProbe = `source /etc/admin-openrc.sh && openstack loadbalancer list -f value -c name 2>/dev/null | sed -n 's/.*cube-advisor-web-\([0-9-]*\)$/\1/p' | tr '-' '.'`

// advisorLBAddrProbe lists the addresses the advisor's own LB Service holds
// on framework fw ("" = any framework), as "vip <addr>" for the Octavia VIP
// and "fip <addr>" for each floating IP on the VIP port.
func advisorLBAddrProbe(fw string) string {
	name := ".*"
	if fw != "" {
		name = regexp.QuoteMeta(fw)
	}
	re := "^kube_service_" + name + "_cube-advisor_cube-advisor$"
	return `source /etc/admin-openrc.sh && for v in $(openstack loadbalancer list -f json 2>/dev/null | jq -r --arg n ` + shellQuote(re) +
		` '.[] | select(.name | test($n)) | .id'); do openstack loadbalancer show "$v" -f json 2>/dev/null | jq -r '"vip \(.vip_address) \(.vip_port_id)"' | while read -r _ a p; do echo "vip $a"; openstack floating ip list --port "$p" -f value -c "Floating IP Address" 2>/dev/null | sed 's/^/fip /'; done; done`
}

// parseOwnLBAddrs reads advisorLBAddrProbe output: every address it holds,
// and the one the install was given (a floating IP, else the VIP).
func parseOwnLBAddrs(lines []string) (all []string, given string) {
	var vip string
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		all = append(all, f[1])
		switch {
		case f[0] == "fip" && given == "":
			given = f[1]
		case f[0] == "vip" && vip == "":
			vip = f[1]
		}
	}
	if given == "" {
		given = vip
	}
	return all, given
}

// suggestAddrs splits free addresses into the install form's suggestions: the
// framework LB IP (kept when the framework exists), then the Advisor LB IP
// (kept when the advisor exists), then up to n web-console addresses (the
// advisor's current ones when it has any).
func suggestAddrs(free []string, fwLB, ownLB string, ownConsole []string, n int) (string, string, []string) {
	var rest []string
	for _, a := range free {
		if a != fwLB && a != ownLB && !sliceHas(ownConsole, a) {
			rest = append(rest, a)
		}
	}
	take := func() string {
		if len(rest) == 0 {
			return ""
		}
		a := rest[0]
		rest = rest[1:]
		return a
	}
	if fwLB == "" {
		fwLB = take()
	}
	if ownLB == "" {
		ownLB = take()
	}
	if len(ownConsole) > 0 {
		return fwLB, ownLB, ownConsole
	}
	if len(rest) > n {
		rest = rest[:n]
	}
	return fwLB, ownLB, rest
}

// storageProbe reads the cluster's default cinder volume type (falling back to
// the first type) — the storage_backend the image-import CLI validates against.
const storageProbe = `source /etc/admin-openrc.sh && { openstack volume type list --default -f value -c Name 2>/dev/null; openstack volume type list -f value -c Name 2>/dev/null; } | grep -v '^$' | head -1`

// existingFrameworkLBProbe resolves a framework's registry hostname; a non-empty
// result is that framework's existing ingress IP. Reusing it means a CMP install
// into an already-created framework points its registry check at the real
// ingress instead of a new first-free address that nothing is listening on.
func existingFrameworkLBProbe(framework string) string {
	// Resolve via the node's own IP (its designate/dnsmasq resolves cluster
	// hostnames; the default resolver does not).
	return fmt.Sprintf(`ip=$(hostname -I | awk '{print $1}'); dig @$ip +short %s.registry.cubecos.com 2>/dev/null | grep -oE '^([0-9]+\.){3}[0-9]+$' | head -1`, framework)
}

// Introspect dials the cluster and gathers projects, networks, air-gap support,
// and a suggested LB IP for the install form. framework (may be "") is the
// target app-framework: if it already exists, its ingress IP is suggested
// instead of a first-free address. The client is closed on return.
func (m *Manager) Introspect(host, password, framework string) (ClusterQuery, error) {
	var q ClusterQuery
	c, err := m.dial(host, "root", password)
	if err != nil {
		return q, err
	}
	defer c.Close()
	// Projects the image-import CLI accepts as <tenant> for the default domain
	// (openstack's full project list can include ones import rejects).
	q.Projects, err = sshList(c, "hex_sdk os_list_project_by_domain_basic default")
	if err != nil {
		return ClusterQuery{}, err
	}
	q.Networks, err = sshList(c, "source /etc/admin-openrc.sh && openstack network list -f value -c Name")
	if err != nil {
		return ClusterQuery{}, err
	}
	// Air-gap simulation relies on a hex_sdk function present only on newer
	// images (absent on e.g. 3.1.0).
	out, _ := sshList(c, "grep -rlqw airgap_sim_apply /usr/lib/hex_sdk/modules/ && echo yes || echo no")
	q.AirgapSupported = len(out) > 0 && out[0] == "yes"
	// If the target framework already exists, reuse its ingress IP; otherwise
	// suggest the first free IP for a fresh framework.
	if framework != "" {
		if ip, _ := sshList(c, existingFrameworkLBProbe(framework)); len(ip) > 0 && ip[0] != "" {
			q.SuggestedLBIP = ip[0]
		}
	}
	// The advisor's current addresses are kept on an upgrade; anything missing
	// comes from free addresses, the framework LB first, then the Advisor LB
	// IP, then the web console's origins.
	ownLB, _ := sshList(c, advisorLBAddrProbe(framework))
	ownConsole, _ := sshList(c, advisorConsoleAddrProbe)
	want := advisorPoolSize
	if q.SuggestedLBIP == "" {
		want++
	}
	free, _ := sshList(c, fmt.Sprintf(lbIPPoolProbe, want))
	_, own := parseOwnLBAddrs(ownLB)
	q.SuggestedLBIP, q.SuggestedAdvisorLBIP, q.SuggestedAdvisorPool = suggestAddrs(free, q.SuggestedLBIP, own, ownConsole, advisorPoolSize-1)
	// Default storage backend read from the cluster (not hardcoded).
	if st, _ := sshList(c, storageProbe); len(st) > 0 {
		q.SuggestedStorage = st[0]
	}
	// Detect the CubeCOS version and auto-match a manifest.
	manifests := LoadManifests(m.dir.Get())
	q.Manifests = ManifestNames(manifests)
	if ver, _ := sshList(c, "cat /etc/version"); len(ver) > 0 {
		version, build, commit := ParseVersion(ver[0])
		q.Version = version
		if mf := MatchManifest(manifests, version, build, commit); mf != nil {
			q.Manifest = mf.Name
			if mf.Appfw != nil {
				q.ManifestOSImage = mf.Appfw.OSImage
			}
			// only an explicit value overrides the live probe above
			if mf.AirgapSupported != nil {
				q.AirgapSupported = *mf.AirgapSupported
			}
		}
	}
	return q, nil
}

// sshList runs cmd and returns its non-empty output lines.
func sshList(c clusterssh.Client, cmd string) ([]string, error) {
	var out []string
	err := c.Run(context.Background(), cmd, func(l string) {
		if s := strings.TrimSpace(l); s != "" {
			out = append(out, s)
		}
	})
	return out, err
}
