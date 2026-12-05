package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/sensors"
	"github.com/totallynotzahar/unfairD/internal/topology"
	"github.com/totallynotzahar/unfairD/internal/worker"
)

const defaultShutdownTimeout = 3 * time.Second

// ErrNotRunning is returned when a control request is sent to a stopped Dispatcher.
var ErrNotRunning = errors.New("dispatcher: not running")

// Options configures a Dispatcher instance.
type Options struct {
	Config          *config.GlobalConfig
	Topology        *topology.Topology
	Proc            procfs.Reader
	Enforcer        *enforcer.Enforcer
	Compositor      *compositor.Manager
	ProcSource      sensors.ProcessSource
	PowerSource     sensors.PowerSource
	Logger          *slog.Logger
	SelfPID         int
	ShutdownTimeout time.Duration
}

// DaemonStatus is a structured runtime snapshot exposed to CLI/IPC (`unfaird status`).
type DaemonStatus struct {
	Paused               bool                   `json:"paused"`
	PausedSince          *time.Time             `json:"paused_since,omitempty"`
	PowerProfile         string                 `json:"power_profile"`
	PowerProfilesEnabled bool                   `json:"power_profiles_enabled"`
	CompositorStack      string                 `json:"compositor_stack"`
	Compositor           compositor.State       `json:"compositor"`
	ActiveTags           []string               `json:"active_tags"`
	Managed              []worker.Status        `json:"managed"`
	ResyncCount          int64                  `json:"resync_count"`
	Warnings             []config.ConfigWarning `json:"warnings,omitempty"`
}

// PauseResult summarizes a live daemon pause or resume transition (`unfaird pause` / `unfaird resume`).
type PauseResult struct {
	Paused            bool       `json:"paused"`
	AlreadyInState    bool       `json:"already_in_state,omitempty"`
	PausedSince       *time.Time `json:"paused_since,omitempty"`
	RevertedProcesses int        `json:"reverted_processes,omitempty"`
	ManagedProcesses  int        `json:"managed_processes,omitempty"`
	CompositorBoosted bool       `json:"compositor_boosted"`
}

// InspectResult describes how unfaird classifies and resolves a specific PID (`unfaird inspect`).
type InspectResult struct {
	PID             int                         `json:"pid"`
	Paused          bool                        `json:"paused,omitempty"`
	Identity        config.ProcessIdentity      `json:"identity"`
	Matched         bool                        `json:"matched"`
	ProfileName     string                      `json:"profile_name,omitempty"`
	ProfileMeta     *config.ProfileMeta         `json:"profile_meta,omitempty"`
	DisplayProtocol config.DisplayProtocol      `json:"display_protocol,omitempty"`
	Managed         bool                        `json:"managed"`
	Contract        *config.Contract            `json:"contract,omitempty"`
	Worker          *worker.Status              `json:"worker,omitempty"`
	Threads         []enforcer.ThreadInspection `json:"threads,omitempty"`
	Warnings        []config.ProcessWarning     `json:"warnings,omitempty"`
}

// DryRunEntry is a single matched process entry in a read-only dry-run report.
type DryRunEntry struct {
	PID             int                         `json:"pid"`
	Identity        config.ProcessIdentity      `json:"identity"`
	DisplayProtocol config.DisplayProtocol      `json:"display_protocol,omitempty"`
	Contract        config.Contract             `json:"contract"`
	Threads         []enforcer.ThreadInspection `json:"threads,omitempty"`
	Warnings        []config.ProcessWarning     `json:"warnings,omitempty"`
}

// DryRunReport summarizes what unfaird would enforce without touching the OS.
type DryRunReport struct {
	PowerProfile         string                 `json:"power_profile"`
	PowerProfilesEnabled bool                   `json:"power_profiles_enabled"`
	CompositorStack      string                 `json:"compositor_stack"`
	ActiveTags           []string               `json:"active_tags"`
	DesiredMaxRT         int                    `json:"desired_max_rt"`
	NeedCompositorBoost  bool                   `json:"need_compositor_boost"`
	NeedXWaylandBoost    bool                   `json:"need_xwayland_boost"`
	Entries              []DryRunEntry          `json:"entries"`
	Warnings             []config.ConfigWarning `json:"warnings,omitempty"`
}

type managedProc struct {
	identity          config.ProcessIdentity
	profile           *config.Profile
	worker            *worker.Worker
	current           config.Contract
	applied           bool
	rtReadyAt         time.Time
	warmupGen         uint64
	warnings          []config.ProcessWarning
	warnedCodes       map[string]bool
	gamemodeRechecked bool
	displayProto          config.DisplayProtocol
	lastDisplayProbe      time.Time
	displayRechecked      bool
	displayProbeErrLogged bool
}

type warmupTick struct {
	pid int
	gen uint64
}

type controlReq struct {
	fn   func(ctx context.Context) any
	resp chan any
}

// Dispatcher is the event-driven state machine coordinating sensors, per-PID workers,
// Live Hot-Swap reconciliation, and the Compositor State Machine.
type Dispatcher struct {
	cfg             *config.GlobalConfig
	topo            *topology.Topology
	proc            procfs.Reader
	enforcer        *enforcer.Enforcer
	compositor      *compositor.Manager
	procSource      sensors.ProcessSource
	powerSource     sensors.PowerSource
	logger          *slog.Logger
	selfPID         int
	shutdownTimeout time.Duration

	paused          bool
	pausedAt        time.Time
	powerProfile    string
	compositorStack compositor.StackKind
	xwaylandPIDs    []int
	managed         map[int]*managedProc
	toRemove        map[int]*managedProc
	manualOverrides map[string]*config.Policy // keyed by profile name or "pid:<pid>"
	resyncCount     int64

	warmupCh      chan warmupTick
	warmupTimers  map[int]*time.Timer
	nextWarmupGen uint64
	nowFn         func() time.Time

	cmdCh   chan controlReq
	readyCh chan struct{}
	doneCh  chan struct{}
}

// New constructs a Dispatcher from opts.
func New(opts Options) (*Dispatcher, error) {
	if opts.Config == nil {
		return nil, errors.New("dispatcher: config is required")
	}
	if opts.Proc == nil {
		return nil, errors.New("dispatcher: procfs reader is required")
	}
	if opts.Enforcer == nil {
		return nil, errors.New("dispatcher: enforcer is required")
	}
	if opts.Compositor == nil {
		return nil, errors.New("dispatcher: compositor manager is required")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	selfPID := opts.SelfPID
	if selfPID <= 0 {
		selfPID = os.Getpid()
	}
	shutdownTimeout := opts.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = defaultShutdownTimeout
	}

	return &Dispatcher{
		cfg:             opts.Config,
		topo:            opts.Topology,
		proc:            opts.Proc,
		enforcer:        opts.Enforcer,
		compositor:      opts.Compositor,
		procSource:      opts.ProcSource,
		powerSource:     opts.PowerSource,
		logger:          logger,
		selfPID:         selfPID,
		shutdownTimeout: shutdownTimeout,
		powerProfile:    sensors.PowerProfileUnknown,
		compositorStack: compositor.StackNone,
		managed:         make(map[int]*managedProc),
		toRemove:        make(map[int]*managedProc),
		manualOverrides: make(map[string]*config.Policy),
		warmupCh:        make(chan warmupTick, 256),
		warmupTimers:    make(map[int]*time.Timer),
		nowFn:           time.Now,
		cmdCh:           make(chan controlReq),
		readyCh:         make(chan struct{}),
		doneCh:          make(chan struct{}),
	}, nil
}

// Ready is closed once initial cold-start /proc scan and reconciliation have completed.
func (d *Dispatcher) Ready() <-chan struct{} {
	return d.readyCh
}

// Run starts the dispatcher event loop and blocks until ctx is cancelled,
// performing a clean RT-first graceful shutdown before returning.
func (d *Dispatcher) Run(ctx context.Context) error {
	defer close(d.doneCh)

	// Log any non-fatal configuration warnings (fallbacks, RT > 40, compositor ceiling).
	d.logConfigWarnings(d.cfg)

	// Read initial power profile synchronously before subscribing to changes.
	if d.powerSource != nil {
		if prof := d.powerSource.CurrentProfile(); prof != "" {
			d.powerProfile = prof
		}
	}

	// Cold-start one-shot /proc scan and initial reconciliation.
	if err := d.fullResync(ctx); err != nil {
		d.logger.Warn("dispatcher: initial /proc resync returned error", "error", err)
	}

	sensorCtx, cancelSensors := context.WithCancel(ctx)
	var sensorWG sync.WaitGroup

	procCh := make(chan sensors.ProcEvent, 2048)
	if d.procSource != nil {
		sensorWG.Add(1)
		go func() {
			defer sensorWG.Done()
			if err := d.procSource.Run(sensorCtx, procCh); err != nil && sensorCtx.Err() == nil {
				d.logger.Error("dispatcher: process sensor exited with error", "error", err)
			}
		}()
	}

	powerCh := make(chan string, 32)
	if d.powerSource != nil {
		sensorWG.Add(1)
		go func() {
			defer sensorWG.Done()
			if err := d.powerSource.Run(sensorCtx, powerCh); err != nil && sensorCtx.Err() == nil {
				d.logger.Error("dispatcher: power sensor exited with error", "error", err)
			}
		}()
	}

	close(d.readyCh)

	for {
		select {
		case <-ctx.Done():
			cancelSensors()
			d.gracefulShutdown()
			sensorWG.Wait()
			return nil

		case ev := <-procCh:
			d.handleProcEvent(ctx, ev)

		case prof := <-powerCh:
			if prof != "" && prof != d.powerProfile {
				prev := d.powerProfile
				d.powerProfile = prof
				if d.paused {
					d.logger.Debug("dispatcher: power profile changed while paused (deferring reconcile until resume)", "from", prev, "to", prof)
				} else if d.cfg.Sensors.PowerProfiles.IsEnabled() {
					d.logger.Info("dispatcher: power profile changed", "from", prev, "to", prof)
					d.reconcile(ctx)
				} else {
					d.logger.Debug("dispatcher: power profile changed while sensor disabled (staying on general)", "from", prev, "to", prof)
				}
			}

		case tick := <-d.warmupCh:
			d.handleWarmupTick(ctx, tick)

		case req := <-d.cmdCh:
			req.resp <- req.fn(ctx)
		}
	}
}

// Status returns a live status snapshot from the running dispatcher.
func (d *Dispatcher) Status(ctx context.Context) (DaemonStatus, error) {
	res, err := d.doControl(ctx, func(_ context.Context) any {
		return d.buildStatus()
	})
	if err != nil {
		return DaemonStatus{}, err
	}
	return res.(DaemonStatus), nil
}

// Inspect inspects a single PID and returns its match status, resolved contract, and worker metrics.
func (d *Dispatcher) Inspect(ctx context.Context, pid int) (InspectResult, error) {
	return d.InspectWithThreads(ctx, pid, false)
}

// InspectWithThreads inspects a single PID and optionally populates live per-TID scheduling and rule matches.
func (d *Dispatcher) InspectWithThreads(ctx context.Context, pid int, includeThreads bool) (InspectResult, error) {
	type inspectResp struct {
		res InspectResult
		err error
	}
	raw, err := d.doControl(ctx, func(_ context.Context) any {
		r, e := d.inspectPID(pid, includeThreads)
		return inspectResp{res: r, err: e}
	})
	if err != nil {
		return InspectResult{}, err
	}
	out := raw.(inspectResp)
	return out.res, out.err
}

// Pause cleanly reverts all managed processes (SCHED_OTHER nice=0, affinity: all,
// original RLIMIT_RTTIME, restored overridden native threads while leaving untouched
// protected threads intact), stops all workers, restores the compositor from snapshot,
// and halts scheduling enforcement until Resume is called — without stopping the service.
func (d *Dispatcher) Pause(ctx context.Context) (PauseResult, error) {
	raw, err := d.doControl(ctx, func(loopCtx context.Context) any {
		return d.pauseLocked(loopCtx)
	})
	if err != nil {
		return PauseResult{}, err
	}
	return raw.(PauseResult), nil
}

// Resume exits paused state, refreshes power profile state, performs a full /proc scan,
// and reconciles all live workloads using strict compositor-first Hot-Swap ordering.
func (d *Dispatcher) Resume(ctx context.Context) (PauseResult, error) {
	type resumeResp struct {
		res PauseResult
		err error
	}
	raw, err := d.doControl(ctx, func(loopCtx context.Context) any {
		r, e := d.resumeLocked(loopCtx)
		return resumeResp{res: r, err: e}
	})
	if err != nil {
		return PauseResult{}, err
	}
	out := raw.(resumeResp)
	return out.res, out.err
}

func (d *Dispatcher) pauseLocked(ctx context.Context) PauseResult {
	if d.paused {
		var since *time.Time
		if !d.pausedAt.IsZero() {
			ts := d.pausedAt
			since = &ts
		}
		return PauseResult{
			Paused:            true,
			AlreadyInState:    true,
			PausedSince:       since,
			CompositorBoosted: d.compositor.Status().Boosted,
		}
	}

	d.paused = true
	now := d.now()
	d.pausedAt = now
	reverted := d.revertAndStopAll(ctx, true)
	d.logger.Info("dispatcher: paused; reverted all managed workloads and restored compositor",
		"reverted_processes", reverted,
	)

	ts := now
	return PauseResult{
		Paused:            true,
		PausedSince:       &ts,
		RevertedProcesses: reverted,
		ManagedProcesses:  0,
		CompositorBoosted: d.compositor.Status().Boosted,
	}
}

func (d *Dispatcher) resumeLocked(ctx context.Context) (PauseResult, error) {
	if !d.paused {
		return PauseResult{
			Paused:            false,
			AlreadyInState:    true,
			ManagedProcesses:  len(d.managed),
			CompositorBoosted: d.compositor.Status().Boosted,
		}, nil
	}

	d.paused = false
	d.pausedAt = time.Time{}
	if d.cfg.Sensors.PowerProfiles.IsEnabled() && d.powerSource != nil {
		if prof := d.powerSource.CurrentProfile(); prof != "" {
			d.powerProfile = prof
		}
	}
	err := d.fullResync(ctx)
	d.logger.Info("dispatcher: resumed; reconciled live workloads",
		"managed_processes", len(d.managed),
		"compositor_boosted", d.compositor.Status().Boosted,
	)
	return PauseResult{
		Paused:            false,
		ManagedProcesses:  len(d.managed),
		CompositorBoosted: d.compositor.Status().Boosted,
	}, err
}

// Reload atomically replaces the active configuration, updates Enforcer & Compositor settings,
// runs a full /proc resync, and reconciles all workers with strict Live Hot-Swap ordering.
// When paused, the new configuration is staged without enforcing tweaks until Resume.
func (d *Dispatcher) Reload(ctx context.Context, newCfg *config.GlobalConfig) error {
	if newCfg == nil {
		return errors.New("dispatcher: reload config is nil")
	}
	raw, err := d.doControl(ctx, func(loopCtx context.Context) any {
		d.cfg = newCfg
		d.logConfigWarnings(newCfg)
		d.enforcer.SetRTTimeLimitUS(newCfg.RTTimeLimitUS())
		d.compositor.UpdateConfig(newCfg.Compositor)
		if newCfg.Sensors.PowerProfiles.IsEnabled() && d.powerSource != nil {
			if prof := d.powerSource.CurrentProfile(); prof != "" {
				d.powerProfile = prof
			}
		}
		if d.paused {
			d.logger.Info("dispatcher: configuration reloaded while paused (enforcement deferred until resume)")
			return nil
		}
		return d.fullResync(loopCtx)
	})
	if err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	return raw.(error)
}

// ConfigWarnings returns RT warnings for a manual override against the current active configuration.
func (d *Dispatcher) CheckManualOverrideWarnings(ctx context.Context, target string, pol *config.Policy) []config.ConfigWarning {
	if pol == nil {
		return nil
	}
	raw, err := d.doControl(ctx, func(_ context.Context) any {
		return config.CheckPolicyRTWarnings(d.cfg, "override:"+target, "policy", *pol)
	})
	if err != nil || raw == nil {
		return nil
	}
	return raw.([]config.ConfigWarning)
}

// SetManualOverride sets (or clears, when pol == nil) a manual policy override
// for a profile name or "pid:<N>" target and reconciles immediately (unless paused).
func (d *Dispatcher) SetManualOverride(ctx context.Context, target string, pol *config.Policy) error {
	_, err := d.doControl(ctx, func(loopCtx context.Context) any {
		if pol == nil {
			delete(d.manualOverrides, target)
		} else {
			cp := *pol
			d.manualOverrides[target] = &cp
		}
		if !d.paused {
			d.reconcile(loopCtx)
		}
		return nil
	})
	return err
}

// TriggerResync requests an immediate full /proc scan and reconciliation (no-op while paused).
func (d *Dispatcher) TriggerResync(ctx context.Context) error {
	raw, err := d.doControl(ctx, func(loopCtx context.Context) any {
		if d.paused {
			return nil
		}
		return d.fullResync(loopCtx)
	})
	if err != nil {
		return err
	}
	if raw == nil {
		return nil
	}
	return raw.(error)
}

// DryRun evaluates the current system /proc state against cfg without issuing any syscalls.
// Safe to call standalone (without Run) for `unfaird dry-run`.
func DryRun(cfg *config.GlobalConfig, proc procfs.Reader, powerProfile string, selfPID int) (DryRunReport, error) {
	return DryRunWithOptions(cfg, proc, nil, nil, powerProfile, selfPID, false)
}

// DryRunWithOptions evaluates the current system /proc state against cfg without issuing any mutating syscalls,
// optionally populating per-thread inspection rows when includeThreads is true.
func DryRunWithOptions(
	cfg *config.GlobalConfig,
	proc procfs.Reader,
	topo *topology.Topology,
	ops enforcer.SyscallOps,
	powerProfile string,
	selfPID int,
	includeThreads bool,
) (DryRunReport, error) {
	if cfg == nil {
		return DryRunReport{}, errors.New("dispatcher: config is required")
	}
	if proc == nil {
		return DryRunReport{}, errors.New("dispatcher: procfs reader is required")
	}
	if selfPID <= 0 {
		selfPID = os.Getpid()
	}
	powerEnabled := cfg.Sensors.PowerProfiles.IsEnabled()
	forcePower := false
	if powerProfile == "" {
		if powerEnabled {
			powerProfile = sensors.PowerProfileUnknown
		} else {
			powerProfile = "disabled"
		}
	} else if !powerEnabled && powerProfile != "disabled" && powerProfile != sensors.PowerProfileUnknown {
		forcePower = true
	}

	procs, err := proc.ListProcesses()
	if err != nil {
		return DryRunReport{}, fmt.Errorf("dispatcher: dry-run scan /proc: %w", err)
	}
	stack := compositor.DetectStack(procs)
	xwayPIDs := stack.XWaylandPIDs()

	type matchedItem struct {
		identity config.ProcessIdentity
		profile  *config.Profile
	}
	var matched []matchedItem
	activeTagSet := make(map[string]struct{})
	for _, p := range procs {
		prof := cfg.MatchProcessWithSelfPID(p, selfPID)
		if prof == nil {
			continue
		}
		matched = append(matched, matchedItem{identity: p, profile: prof})
		for _, tag := range prof.Tags {
			activeTagSet[tag] = struct{}{}
		}
	}
	slices.SortFunc(matched, func(a, b matchedItem) int {
		return a.identity.PID - b.identity.PID
	})

	env := config.EnvContext{
		PowerProfile:    powerProfile,
		ForcePowerPlan:  forcePower,
		ActiveTags:      activeTagSet,
		CompositorStack: string(stack.Kind),
	}

	var inspector *enforcer.Enforcer
	if includeThreads {
		inspector = enforcer.New(proc, ops)
	}

	report := DryRunReport{
		PowerProfile:         powerProfile,
		PowerProfilesEnabled: powerEnabled,
		CompositorStack:      string(stack.Kind),
		ActiveTags:           sortedKeys(activeTagSet),
		Entries:              make([]DryRunEntry, 0, len(matched)),
		Warnings:             slices.Clone(cfg.Warnings),
	}
	for _, item := range matched {
		c := config.Resolve(cfg, item.profile, env)
		proto, procNeedXWay, _ := classifyProcessDisplay(proc, stack.Kind, xwayPIDs, item.identity.PID, item.profile.EffectiveWayland())
		if c.NeedsCompositorBoost() {
			report.NeedCompositorBoost = true
			if maxBoost := c.MaxBoostedRT(); maxBoost > report.DesiredMaxRT {
				report.DesiredMaxRT = maxBoost
			}
			if procNeedXWay {
				report.NeedXWaylandBoost = true
			}
		}
		entry := DryRunEntry{
			PID:             item.identity.PID,
			Identity:        item.identity,
			DisplayProtocol: proto,
			Contract:        c,
			Warnings:        detectProcessWarnings(proc, item.identity.PID),
		}
		if includeThreads && inspector != nil {
			if rows, err := inspector.InspectThreads(item.identity.PID, buildInspectTarget(c, topo)); err == nil {
				entry.Threads = rows
			}
		}
		report.Entries = append(report.Entries, entry)
	}
	return report, nil
}

func (d *Dispatcher) doControl(ctx context.Context, fn func(context.Context) any) (any, error) {
	resp := make(chan any, 1)
	select {
	case d.cmdCh <- controlReq{fn: fn, resp: resp}:
	case <-d.doneCh:
		return nil, ErrNotRunning
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	select {
	case v := <-resp:
		return v, nil
	case <-d.doneCh:
		return nil, ErrNotRunning
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *Dispatcher) handleProcEvent(ctx context.Context, ev sensors.ProcEvent) {
	if d.paused {
		return
	}
	switch ev.Kind {
	case sensors.ProcEventFork:
		// Notify worker for child_tgid non-blockingly so Netlink reading never stalls.
		if mp, ok := d.managed[ev.PID]; ok {
			if !mp.gamemodeRechecked && len(mp.warnings) == 0 {
				mp.gamemodeRechecked = true
				d.refreshProcessWarnings(mp)
			}
			// GUI sockets (X11/XWayland) often open shortly after EXEC once SDL/GL initializes.
			// Lazily re-probe wayland: "auto" boosted processes on fork (rate-limited) so
			// Xwayland is elevated as soon as the X11 connection appears.
			if mp.profile.EffectiveWayland() == config.WaylandAuto &&
				mp.displayProto != config.DisplayXWayland &&
				mp.current.NeedsCompositorBoost() &&
				d.compositorStack == compositor.StackWayland &&
				len(d.xwaylandPIDs) > 0 {
				force := !mp.displayRechecked
				mp.displayRechecked = true
				if changed, needXWay := d.probeDisplayProtocol(mp, force); changed && needXWay {
					if mp.worker != nil {
						mp.worker.NotifyFork()
					}
					d.reconcile(ctx)
					return
				}
			}
			if mp.worker != nil {
				mp.worker.NotifyFork()
				return
			}
		}
		// If a managed process forked a brand-new child process (child_pid == child_tgid != parent_tgid)
		// that did not exec, inspect it so forked workers can be matched immediately.
		if ev.PID > 0 && ev.PID == ev.TID && ev.PID != ev.ParentPID {
			if _, parentManaged := d.managed[ev.ParentPID]; parentManaged {
				d.inspectAndMatchExec(ctx, ev.PID)
			}
		}

	case sensors.ProcEventExec:
		d.inspectAndMatchExec(ctx, ev.PID)

	case sensors.ProcEventExit:
		// CRITICAL: only terminate the worker when the thread group leader exits
		// (process_pid == process_tgid). Auxiliary thread exits (.NET/JVM thread pools)
		// must NEVER kill the worker.
		if !ev.IsProcessExit() {
			return
		}
		if idx := slices.Index(d.xwaylandPIDs, ev.PID); idx >= 0 {
			d.xwaylandPIDs = slices.Delete(d.xwaylandPIDs, idx, idx+1)
		}
		mp, ok := d.managed[ev.PID]
		if !ok {
			return
		}
		d.cancelWarmupTimer(ev.PID)
		if mp.worker != nil {
			mp.worker.Stop()
		}
		d.enforcer.ForgetProcess(ev.PID)
		delete(d.managed, ev.PID)
		d.reconcile(ctx)

	case sensors.ProcEventResync:
		d.logger.Warn("dispatcher: process event resync requested", "reason", ev.Reason)
		if err := d.fullResync(ctx); err != nil {
			d.logger.Warn("dispatcher: resync failed", "error", err)
		}
	}
}

func (d *Dispatcher) inspectAndMatchExec(ctx context.Context, pid int) {
	if pid <= 0 || pid == d.selfPID {
		return
	}
	id, err := d.proc.ReadProcess(pid)
	if err != nil {
		if !procfs.IsNotExist(err) {
			d.logger.Debug("dispatcher: read exec process failed", "pid", pid, "error", err)
		}
		return
	}

	// Update cached compositor stack & Xwayland PIDs if a graphical stack daemon just started
	// (including KDE Plasma's lazy-launched Xwayland).
	if role, ok := compositor.ClassifyProcess(id); ok {
		switch role {
		case compositor.RoleKWinWayland:
			d.compositorStack = compositor.StackWayland
		case compositor.RoleXWayland:
			d.compositorStack = compositor.StackWayland
			if !slices.Contains(d.xwaylandPIDs, id.PID) {
				d.xwaylandPIDs = append(d.xwaylandPIDs, id.PID)
				slices.Sort(d.xwaylandPIDs)
			}
		case compositor.RoleXorg, compositor.RoleKWinX11:
			if d.compositorStack != compositor.StackWayland {
				d.compositorStack = compositor.StackX11
			}
		}
	}

	prof := d.cfg.MatchProcessWithSelfPID(id, d.selfPID)
	if prof == nil {
		if old, exists := d.managed[pid]; exists {
			d.cancelWarmupTimer(pid)
			delete(d.managed, pid)
			d.toRemove[pid] = old
			d.reconcile(ctx)
		}
		return
	}

	if existing, exists := d.managed[pid]; exists {
		existing.identity = id
		existing.profile = prof
		existing.gamemodeRechecked = false
		existing.displayProto = ""
		existing.lastDisplayProbe = time.Time{}
		existing.displayRechecked = false
		d.refreshProcessWarnings(existing)
		d.setWarmupDeadline(pid, existing, d.computeRTReadyAt(pid, prof, true))
	} else {
		mp := &managedProc{
			identity: id,
			profile:  prof,
		}
		d.refreshProcessWarnings(mp)
		d.setWarmupDeadline(pid, mp, d.computeRTReadyAt(pid, prof, true))
		d.managed[pid] = mp
	}
	d.reconcile(ctx)
}

func (d *Dispatcher) fullResync(ctx context.Context) error {
	procs, err := d.proc.ListProcesses()
	if err != nil {
		return fmt.Errorf("dispatcher: full /proc resync: %w", err)
	}
	d.resyncCount++

	stack := compositor.DetectStack(procs)
	d.compositorStack = stack.Kind
	d.xwaylandPIDs = stack.XWaylandPIDs()

	alive := make(map[int]config.ProcessIdentity, len(procs))
	for _, p := range procs {
		alive[p.PID] = p
	}

	// 1. Clean up workers whose PIDs vanished while events were missed.
	for pid, mp := range d.managed {
		if _, ok := alive[pid]; !ok {
			d.cancelWarmupTimer(pid)
			if mp.worker != nil {
				mp.worker.Stop()
			}
			d.enforcer.ForgetProcess(pid)
			delete(d.managed, pid)
		}
	}

	// 2. Match every live process against the active configuration.
	for _, p := range procs {
		prof := d.cfg.MatchProcessWithSelfPID(p, d.selfPID)
		if prof == nil {
			if old, exists := d.managed[p.PID]; exists {
				d.cancelWarmupTimer(p.PID)
				delete(d.managed, p.PID)
				d.toRemove[p.PID] = old
			}
			continue
		}
		if existing, exists := d.managed[p.PID]; exists {
			existing.identity = p
			existing.profile = prof
			d.refreshProcessWarnings(existing)
			if prof.RTDelayMS <= 0 {
				d.clearWarmup(p.PID, existing)
			} else if !existing.rtReadyAt.IsZero() {
				// If a config reload shortened rt_delay_ms, clamp the deadline earlier.
				newReady := d.computeRTReadyAt(p.PID, prof, false)
				if newReady.IsZero() {
					d.clearWarmup(p.PID, existing)
				} else if newReady.Before(existing.rtReadyAt) {
					d.setWarmupDeadline(p.PID, existing, newReady)
				}
			}
		} else {
			mp := &managedProc{
				identity: p,
				profile:  prof,
			}
			d.refreshProcessWarnings(mp)
			d.setWarmupDeadline(p.PID, mp, d.computeRTReadyAt(p.PID, prof, false))
			d.managed[p.PID] = mp
		}
	}

	d.reconcile(ctx)
	return nil
}

// reconcile computes contracts for all managed processes and applies transitions
// using a strict synchronous ack-barrier:
//
//	Phase 1 (RT Exit / Downgrade): revert exiting/unmatched RT workers -> wait for ack from ALL.
//	Phase 2 (Compositor):          EnsureBoost(req) if any RT or opt-in SCHED_OTHER workload needs boost,
//	                               OR Restore() if none need boost (strictly AFTER Phase 1 acks).
//	Phase 3 (RT Entry / Updates):  apply RT & normal contracts -> wait for ack from ALL
//	                               (strictly AFTER Phase 2 EnsureBoost completes).
func (d *Dispatcher) reconcile(ctx context.Context) {
	activeTags := d.collectActiveTags()
	pids := d.sortedManagedPIDs()

	desired := make(map[int]config.Contract, len(pids))
	desiredMaxRT := 0
	needBoost := false
	needXWayland := false
	now := d.now()

	for _, pid := range pids {
		mp := d.managed[pid]
		env := config.EnvContext{
			PowerProfile:    d.powerProfile,
			ActiveTags:      activeTags,
			CompositorStack: string(d.compositorStack),
			ManualOverride:  d.manualOverrideFor(pid, mp.profile.Name),
		}
		c := config.Resolve(d.cfg, mp.profile, env)

		if c.HasRT() && env.ManualOverride == nil && !mp.rtReadyAt.IsZero() {
			if remaining := mp.rtReadyAt.Sub(now); remaining > 0 {
				c = clampContractForRTWarmup(c, mp.profile, remaining)
				d.ensureWarmupTimer(pid, mp, remaining)
			} else {
				d.clearWarmup(pid, mp)
			}
		} else if !mp.rtReadyAt.IsZero() {
			if !now.Before(mp.rtReadyAt) {
				d.clearWarmup(pid, mp)
			} else {
				// Not currently targeting RT (e.g. balanced mode or manual override):
				// cancel timer until needed, but retain rtReadyAt in case power switches to performance.
				d.cancelWarmupTimer(pid)
			}
		}

		desired[pid] = c
		if c.NeedsCompositorBoost() {
			needBoost = true
			if maxBoost := c.MaxBoostedRT(); maxBoost > desiredMaxRT {
				desiredMaxRT = maxBoost
			}
			if _, procNeedXWay := d.probeDisplayProtocol(mp, true); procNeedXWay {
				needXWayland = true
			}
		} else {
			d.setStaticDisplayProtocol(mp)
		}
	}

	// Phase 1A: Revert and stop live processes that are no longer matched (e.g. after exec or reload).
	if len(d.toRemove) > 0 {
		remPIDs := make([]int, 0, len(d.toRemove))
		for pid := range d.toRemove {
			remPIDs = append(remPIDs, pid)
		}
		slices.Sort(remPIDs)

		for _, pid := range remPIDs {
			mp := d.toRemove[pid]
			if mp.worker != nil {
				if mp.applied && (mp.current.HasRT() || mp.current.HasPinnedAffinity() || d.enforcer.HasSavedNative(pid)) {
					revert := safeRevertContract(mp.profile.Name, mp.current.ProtectedThreads)
					if err := mp.worker.UpdateContract(ctx, revert); err != nil && !errors.Is(err, worker.ErrWorkerStopped) {
						d.logger.Warn("dispatcher: revert unmatched worker failed", "pid", pid, "error", err)
					}
				}
				mp.worker.Stop()
			}
			d.enforcer.ForgetProcess(pid)
			delete(d.toRemove, pid)
		}
	}

	// Phase 1B: Synchronously downgrade/exit any worker leaving RT or reducing its max RT priority
	// (across both process baseline policy and per-profile thread_rules) and wait for every ack
	// BEFORE touching the compositor.
	for _, pid := range pids {
		mp := d.managed[pid]
		want := desired[pid]
		if mp.worker == nil || !mp.applied {
			continue
		}
		leavingRT := mp.current.HasRT() && !want.HasRT()
		loweringRT := mp.current.HasRT() && want.HasRT() && want.MaxRT() < mp.current.MaxRT()
		if !leavingRT && !loweringRT {
			continue
		}

		if err := mp.worker.UpdateContract(ctx, want); err != nil && !errors.Is(err, worker.ErrWorkerStopped) {
			d.logger.Warn("dispatcher: RT downgrade ack failed", "pid", pid, "error", err)
		}
		mp.current = want
		mp.applied = true
	}

	// Phase 2: Update Compositor State Machine.
	// - Entering RT / opt-in SCHED_OTHER boost / changing ladder step / toggling XWayland need:
	//   EnsureBoost completes synchronously BEFORE Phase 3.
	// - Leaving boosted state completely: Restore runs strictly AFTER Phase 1B acks from all RT workers.
	compState := d.compositor.Status()
	if needBoost {
		wantXWayBoost := d.compositorStack == compositor.StackWayland && needXWayland && len(d.xwaylandPIDs) > 0
		if !compState.Boosted || compState.CurrentMaxRT != desiredMaxRT || compState.XWaylandBoosted != wantXWayBoost {
			req := compositor.BoostRequest{
				MaxRT:        desiredMaxRT,
				NeedBoost:    true,
				NeedXWayland: needXWayland,
			}
			if err := d.compositor.EnsureBoost(req); err != nil {
				d.logger.Warn("dispatcher: compositor EnsureBoost failed",
					"max_rt", desiredMaxRT,
					"need_xwayland", needXWayland,
					"error", err,
				)
			}
		}
	} else if compState.Boosted {
		if err := d.compositor.Restore(); err != nil {
			d.logger.Warn("dispatcher: compositor Restore failed", "error", err)
		}
	}

	// Phase 3: Start new workers and synchronously apply remaining/RT-entry contracts.
	for _, pid := range pids {
		mp := d.managed[pid]
		want := desired[pid]
		if mp.worker == nil {
			mp.worker = worker.New(mp.identity, d.enforcer, d.topo, d.logger)
		}

		needsApply := !mp.applied ||
			!mp.current.EqualTarget(want) ||
			mp.current.WorkerMode != want.WorkerMode ||
			mp.current.DebounceMS != want.DebounceMS ||
			mp.current.ResyncMS != want.ResyncMS

		if needsApply {
			if err := mp.worker.UpdateContract(ctx, want); err != nil && !errors.Is(err, worker.ErrWorkerStopped) {
				d.logger.Warn("dispatcher: apply contract failed", "pid", pid, "profile", mp.profile.Name, "error", err)
			}
			mp.current = want
			mp.applied = true
		} else {
			mp.current = want
		}
	}
}

// gracefulShutdown enforces the strict shutdown invariant:
//  1. Synchronously revert all active RT (and pinned) workers to SCHED_OTHER + affinity: all
//     and wait for ack from every worker.
//  2. Stop all worker goroutines so no further syscalls can fire.
//  3. Restore compositor threads strictly from snapshot.
func (d *Dispatcher) gracefulShutdown() {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), d.shutdownTimeout)
	defer cancel()
	d.revertAndStopAll(shutdownCtx, false)
}

// revertAndStopAll reverts managed workers, stops every worker goroutine, and restores
// the compositor from snapshot strictly AFTER all workers have reverted and exited.
// When revertAllApplied is true (used by Pause for clean A/B baseline), every applied
// managed process — including non-RT nice tweaks — is reverted to SCHED_OTHER nice=0
// and affinity: all while keeping untouched protected_threads intact.
func (d *Dispatcher) revertAndStopAll(ctx context.Context, revertAllApplied bool) int {
	// Cancel all pending RT warm-up timers first so none can fire during teardown.
	for pid, t := range d.warmupTimers {
		t.Stop()
		delete(d.warmupTimers, pid)
	}

	pids := d.sortedManagedPIDs()
	reverted := 0

	// Step 1: Synchronous revert with ack barrier for every affected worker.
	for _, pid := range pids {
		mp := d.managed[pid]
		if mp.worker == nil || !mp.applied {
			continue
		}
		needsRevert := revertAllApplied ||
			mp.current.HasRT() ||
			mp.current.HasPinnedAffinity() ||
			d.enforcer.HasSavedNative(pid)
		if needsRevert {
			revert := safeRevertContract(mp.profile.Name, mp.current.ProtectedThreads)
			if err := mp.worker.UpdateContract(ctx, revert); err != nil && !errors.Is(err, worker.ErrWorkerStopped) {
				d.logger.Warn("dispatcher: revert worker failed", "pid", pid, "error", err)
			}
			mp.current = revert
			reverted++
		}
	}

	// Also revert any pending unmatched workers waiting in toRemove.
	if len(d.toRemove) > 0 {
		remPIDs := make([]int, 0, len(d.toRemove))
		for pid := range d.toRemove {
			remPIDs = append(remPIDs, pid)
		}
		slices.Sort(remPIDs)
		for _, pid := range remPIDs {
			mp := d.toRemove[pid]
			if mp.worker == nil || !mp.applied {
				continue
			}
			needsRevert := revertAllApplied ||
				mp.current.HasRT() ||
				mp.current.HasPinnedAffinity() ||
				d.enforcer.HasSavedNative(pid)
			if needsRevert {
				revert := safeRevertContract(mp.profile.Name, mp.current.ProtectedThreads)
				if err := mp.worker.UpdateContract(ctx, revert); err != nil && !errors.Is(err, worker.ErrWorkerStopped) {
					d.logger.Warn("dispatcher: revert unmatched worker failed", "pid", pid, "error", err)
				}
				reverted++
			}
		}
	}

	// Step 2: Stop every worker goroutine and wait until fully exited.
	for _, pid := range pids {
		mp := d.managed[pid]
		if mp.worker != nil {
			mp.worker.Stop()
		}
		d.enforcer.ForgetProcess(pid)
		delete(d.managed, pid)
	}
	for pid, mp := range d.toRemove {
		if mp.worker != nil {
			mp.worker.Stop()
		}
		d.enforcer.ForgetProcess(pid)
		delete(d.toRemove, pid)
	}

	// Step 3: Restore compositor threads strictly AFTER all RT workers have reverted and stopped.
	if err := d.compositor.Restore(); err != nil {
		d.logger.Warn("dispatcher: compositor Restore failed", "error", err)
	}
	return reverted
}

func (d *Dispatcher) buildStatus() DaemonStatus {
	pids := d.sortedManagedPIDs()
	managed := make([]worker.Status, 0, len(pids))
	for _, pid := range pids {
		mp := d.managed[pid]
		d.refreshProcessWarnings(mp)
		if mp.worker != nil {
			st := mp.worker.Status()
			st.DisplayProtocol = mp.displayProto
			if len(mp.warnings) > 0 {
				st.Warnings = slices.Clone(mp.warnings)
			}
			managed = append(managed, st)
		}
	}
	effectivePower := d.powerProfile
	powerEnabled := d.cfg.Sensors.PowerProfiles.IsEnabled()
	if !powerEnabled {
		effectivePower = "disabled"
	}
	var pausedSince *time.Time
	if d.paused && !d.pausedAt.IsZero() {
		ts := d.pausedAt
		pausedSince = &ts
	}
	return DaemonStatus{
		Paused:               d.paused,
		PausedSince:          pausedSince,
		PowerProfile:         effectivePower,
		PowerProfilesEnabled: powerEnabled,
		CompositorStack:      string(d.compositorStack),
		Compositor:           d.compositor.Status(),
		ActiveTags:           sortedKeys(d.collectActiveTags()),
		Managed:              managed,
		ResyncCount:          d.resyncCount,
		Warnings:             slices.Clone(d.cfg.Warnings),
	}
}

func (d *Dispatcher) inspectPID(pid int, includeThreads bool) (InspectResult, error) {
	if mp, ok := d.managed[pid]; ok {
		d.refreshProcessWarnings(mp)
		if mp.displayProto == "" {
			d.probeDisplayProtocol(mp, true)
		}
		c := mp.current
		var ws *worker.Status
		if mp.worker != nil {
			st := mp.worker.Status()
			st.DisplayProtocol = mp.displayProto
			if len(mp.warnings) > 0 {
				st.Warnings = slices.Clone(mp.warnings)
			}
			ws = &st
		}
		var metaPtr *config.ProfileMeta
		if !mp.profile.Meta.IsEmpty() {
			cp := mp.profile.Meta.Clone()
			metaPtr = &cp
		}
		res := InspectResult{
			PID:             pid,
			Paused:          d.paused,
			Identity:        mp.identity,
			Matched:         true,
			ProfileName:     mp.profile.Name,
			ProfileMeta:     metaPtr,
			DisplayProtocol: mp.displayProto,
			Managed:         true,
			Contract:        &c,
			Worker:          ws,
			Warnings:        slices.Clone(mp.warnings),
		}
		if includeThreads {
			if rows, err := d.enforcer.InspectThreads(pid, buildInspectTarget(c, d.topo)); err == nil {
				res.Threads = rows
			}
		}
		return res, nil
	}

	id, err := d.proc.ReadProcess(pid)
	if err != nil {
		return InspectResult{}, err
	}
	warns := detectProcessWarnings(d.proc, pid)
	prof := d.cfg.MatchProcessWithSelfPID(id, d.selfPID)
	if prof == nil {
		return InspectResult{
			PID:      pid,
			Paused:   d.paused,
			Identity: id,
			Matched:  false,
			Managed:  false,
			Warnings: warns,
		}, nil
	}

	env := config.EnvContext{
		PowerProfile:    d.powerProfile,
		ActiveTags:      d.collectActiveTags(),
		CompositorStack: string(d.compositorStack),
		ManualOverride:  d.manualOverrideFor(pid, prof.Name),
	}
	c := config.Resolve(d.cfg, prof, env)
	proto, _, _ := classifyProcessDisplay(d.proc, d.compositorStack, d.xwaylandPIDs, pid, prof.EffectiveWayland())
	var metaPtr *config.ProfileMeta
	if !prof.Meta.IsEmpty() {
		cp := prof.Meta.Clone()
		metaPtr = &cp
	}
	res := InspectResult{
		PID:             pid,
		Paused:          d.paused,
		Identity:        id,
		Matched:         true,
		ProfileName:     prof.Name,
		ProfileMeta:     metaPtr,
		DisplayProtocol: proto,
		Managed:         false,
		Contract:        &c,
		Warnings:        warns,
	}
	if includeThreads {
		if rows, err := d.enforcer.InspectThreads(pid, buildInspectTarget(c, d.topo)); err == nil {
			res.Threads = rows
		}
	}
	return res, nil
}

func buildInspectTarget(c config.Contract, topo *topology.Topology) enforcer.ApplyTarget {
	return enforcer.ApplyTarget{
		Scheduler:        c.Scheduler,
		Priority:         c.Priority,
		Nice:             c.Nice,
		AffinityRole:     c.Affinity,
		RespectProtected: true,
		ProtectedThreads: c.ProtectedThreads,
		ThreadRules:      c.ThreadRules,
		Topo:             topo,
	}
}

func (d *Dispatcher) collectActiveTags() map[string]struct{} {
	tags := make(map[string]struct{})
	for _, mp := range d.managed {
		for _, tag := range mp.profile.Tags {
			tags[tag] = struct{}{}
		}
	}
	return tags
}

func (d *Dispatcher) sortedManagedPIDs() []int {
	pids := make([]int, 0, len(d.managed))
	for pid := range d.managed {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}

func (d *Dispatcher) manualOverrideFor(pid int, profileName string) *config.Policy {
	if pol, ok := d.manualOverrides["pid:"+strconv.Itoa(pid)]; ok {
		return pol
	}
	if pol, ok := d.manualOverrides[profileName]; ok {
		return pol
	}
	return nil
}

func safeRevertContract(profileName string, protected []config.ThreadRule) config.Contract {
	prot := make([]config.ThreadRule, 0, len(protected))
	for _, r := range protected {
		cp := r.Clone()
		cp.Action = config.ThreadActionProtect
		cp.General = nil
		cp.Policy = nil
		cp.PowerPlans = config.PowerPlansConfig{}
		prot = append(prot, cp)
	}
	if len(prot) == 0 {
		prot = config.DefaultProtectedThreads()
	}
	return config.Contract{
		ProfileName:      profileName,
		Scheduler:        config.SchedOther,
		Priority:         0,
		Nice:             0,
		Affinity:         topology.RoleAll,
		WorkerMode:       config.WorkerOneshot,
		ProtectedThreads: prot,
		RestoreNative:    true,
	}
}

func (d *Dispatcher) logConfigWarnings(cfg *config.GlobalConfig) {
	if cfg == nil {
		return
	}
	for _, w := range cfg.Warnings {
		d.logger.Warn("config warning",
			"code", w.Code,
			"scope", w.Scope,
			"field", w.Field,
			"raw", w.RawValue,
			"fallback", w.Fallback,
			"message", w.Message,
		)
	}
}

func (d *Dispatcher) now() time.Time {
	if d.nowFn != nil {
		return d.nowFn()
	}
	return time.Now()
}

func (d *Dispatcher) cancelWarmupTimer(pid int) {
	if t, ok := d.warmupTimers[pid]; ok {
		t.Stop()
		delete(d.warmupTimers, pid)
	}
}

func (d *Dispatcher) setWarmupDeadline(pid int, mp *managedProc, readyAt time.Time) {
	d.cancelWarmupTimer(pid)
	d.nextWarmupGen++
	mp.warmupGen = d.nextWarmupGen
	mp.rtReadyAt = readyAt
}

func (d *Dispatcher) clearWarmup(pid int, mp *managedProc) {
	d.cancelWarmupTimer(pid)
	mp.rtReadyAt = time.Time{}
}

func (d *Dispatcher) ensureWarmupTimer(pid int, mp *managedProc, wait time.Duration) {
	if _, exists := d.warmupTimers[pid]; exists {
		return
	}
	gen := mp.warmupGen
	d.warmupTimers[pid] = time.AfterFunc(wait, func() {
		select {
		case d.warmupCh <- warmupTick{pid: pid, gen: gen}:
		case <-d.doneCh:
		}
	})
}

func (d *Dispatcher) computeRTReadyAt(pid int, prof *config.Profile, fromExec bool) time.Time {
	if prof == nil || prof.RTDelayMS <= 0 {
		return time.Time{}
	}
	delay := time.Duration(prof.RTDelayMS) * time.Millisecond
	now := d.now()
	// On a live EXEC event, execve just replaced the process image and native audio/RT
	// threads are initializing right now, so always apply the full warm-up window.
	if fromExec {
		return now.Add(delay)
	}
	// On cold-start /proc scan or reload, consult actual process age so already-running
	// workloads skip the warm-up delay immediately.
	if ar, ok := d.proc.(procfs.AgeReader); ok {
		if age, err := ar.ProcessAge(pid); err == nil {
			if age >= delay {
				return time.Time{}
			}
			return now.Add(delay - age)
		}
	}
	return now.Add(delay)
}

func (d *Dispatcher) handleWarmupTick(ctx context.Context, tick warmupTick) {
	if d.paused {
		return
	}
	mp, ok := d.managed[tick.pid]
	if !ok || mp.warmupGen != tick.gen {
		return
	}
	delete(d.warmupTimers, tick.pid)
	mp.rtReadyAt = time.Time{}
	d.refreshProcessWarnings(mp)
	d.logger.Info("dispatcher: RT warm-up finished, reconciling",
		"pid", tick.pid,
		"comm", mp.identity.Comm,
		"profile", mp.profile.Name,
	)
	d.reconcile(ctx)
}

const gamemodeWarningMessage = "gamemoded detected — please remove gamemoderun from launch options"

func detectProcessWarnings(proc procfs.Reader, pid int) []config.ProcessWarning {
	det, ok := proc.(procfs.GamemodeDetector)
	if !ok {
		return nil
	}
	res, err := det.DetectGamemode(pid)
	if err != nil || !res.Detected {
		return nil
	}
	return []config.ProcessWarning{
		{
			Code:    config.WarnGamemodeDetected,
			Source:  res.Source,
			Message: gamemodeWarningMessage,
		},
	}
}

func (d *Dispatcher) refreshProcessWarnings(mp *managedProc) {
	if mp == nil {
		return
	}
	warns := detectProcessWarnings(d.proc, mp.identity.PID)
	mp.warnings = warns
	if len(warns) == 0 {
		return
	}
	if mp.warnedCodes == nil {
		mp.warnedCodes = make(map[string]bool, len(warns))
	}
	for _, w := range warns {
		if mp.warnedCodes[w.Code] {
			continue
		}
		mp.warnedCodes[w.Code] = true
		d.logger.Warn("dispatcher: conflicting wrapper detected on managed process",
			"code", w.Code,
			"pid", mp.identity.PID,
			"comm", mp.identity.Comm,
			"profile", mp.profile.Name,
			"source", w.Source,
			"message", w.Message,
		)
	}
}

// clampContractForRTWarmup holds a newly started RT-eligible process (including any RT rules
// inside thread_rules or overridden protected_threads) in its non-RT general policy (without
// SCHED_RESET_ON_FORK, affinity=all, compositor_boost=false) so native audio/RT threads
// (e.g. PipeWire FF 83) can initialize without hitting Linux kernel EPERM from SCHED_RESET_ON_FORK.
func clampContractForRTWarmup(c config.Contract, prof *config.Profile, remaining time.Duration) config.Contract {
	before := c.Policy().String()
	if maxRT := c.MaxRT(); !c.Scheduler.IsRT() && maxRT > 0 {
		before = fmt.Sprintf("%s (thread_rules maxRT=%d)", before, maxRT)
	}

	if c.Scheduler.IsRT() {
		c.Priority = 0
		if prof != nil && prof.General.Scheduler != "" && !prof.General.Scheduler.IsRT() {
			c.Scheduler = prof.General.Scheduler
			c.Nice = prof.General.NiceValue()
		} else {
			c.Scheduler = config.SchedOther
			c.Nice = -20
		}
		c.Affinity = topology.RoleAll
		c.CompositorBoost = false
	}

	clampRuleSlice := func(rules []config.ThreadRule) []config.ThreadRule {
		if len(rules) == 0 {
			return nil
		}
		out := make([]config.ThreadRule, len(rules))
		for i := range rules {
			r := rules[i].Clone()
			if r.IsEnabled() && r.EffectiveAction() == config.ThreadActionApply && r.Policy != nil && r.Policy.Scheduler.IsRT() {
				fallback := config.Policy{
					Scheduler: config.SchedOther,
					Affinity:  topology.RoleAll,
				}
				n := -20
				if g := r.EffectiveGeneral(); g != nil && g.Scheduler != "" && !g.Scheduler.IsRT() {
					fallback.Scheduler = g.Scheduler
					n = g.NiceValue()
				}
				fallback.Nice = &n
				cb := false
				fallback.CompositorBoost = &cb
				r.Policy = &fallback
			}
			out[i] = r
		}
		return out
	}

	c.ThreadRules = clampRuleSlice(c.ThreadRules)
	c.ProtectedThreads = clampRuleSlice(c.ProtectedThreads)

	delayMS := 0
	if prof != nil {
		delayMS = prof.RTDelayMS
	}
	c.Trace = append(c.Trace, config.ReasonStep{
		Stage:   "rt_warmup",
		Summary: fmt.Sprintf("%s -> %s", before, c.Policy().String()),
		Reason:  fmt.Sprintf("deferring RT for %s (%dms rt_delay_ms) so native audio/RT init completes without SCHED_RESET_ON_FORK", remaining.Round(time.Millisecond), delayMS),
	})
	return c
}

const displayProbeMinInterval = 500 * time.Millisecond

func classifyProcessDisplay(
	proc procfs.Reader,
	stack compositor.StackKind,
	xwaylandPIDs []int,
	pid int,
	mode config.WaylandMode,
) (config.DisplayProtocol, bool, error) {
	switch stack {
	case compositor.StackX11:
		return config.DisplayX11, false, nil
	case compositor.StackWayland:
		switch mode {
		case config.WaylandYes:
			return config.DisplayWayland, false, nil
		case config.WaylandNo:
			return config.DisplayXWayland, true, nil
		default: // WaylandAuto
			if len(xwaylandPIDs) == 0 {
				return config.DisplayWayland, false, nil
			}
			det, ok := proc.(procfs.XWaylandDetector)
			if !ok {
				// Reader without NETLINK_SOCK_DIAG support: fail safe so XWayland isn't starved.
				return config.DisplayUnknown, true, nil
			}
			isXWay, err := det.IsXWaylandClient(pid, xwaylandPIDs)
			if err != nil {
				// Kernel/permission error: fail safe so XWayland isn't starved.
				return config.DisplayUnknown, true, err
			}
			if isXWay {
				return config.DisplayXWayland, true, nil
			}
			return config.DisplayWayland, false, nil
		}
	default:
		return config.DisplayUnknown, false, nil
	}
}

func (d *Dispatcher) setStaticDisplayProtocol(mp *managedProc) {
	if mp == nil || mp.profile == nil {
		return
	}
	switch d.compositorStack {
	case compositor.StackX11:
		mp.displayProto = config.DisplayX11
	case compositor.StackWayland:
		switch mp.profile.EffectiveWayland() {
		case config.WaylandYes:
			mp.displayProto = config.DisplayWayland
		case config.WaylandNo:
			mp.displayProto = config.DisplayXWayland
		default:
			if len(d.xwaylandPIDs) == 0 {
				mp.displayProto = config.DisplayWayland
			}
		}
	}
}

func (d *Dispatcher) probeDisplayProtocol(mp *managedProc, force bool) (changed bool, needXWayland bool) {
	if mp == nil || mp.profile == nil {
		return false, false
	}
	if d.compositorStack != compositor.StackWayland {
		prev := mp.displayProto
		proto, need, _ := classifyProcessDisplay(d.proc, d.compositorStack, d.xwaylandPIDs, mp.identity.PID, mp.profile.EffectiveWayland())
		mp.displayProto = proto
		return proto != prev, need
	}

	mode := mp.profile.EffectiveWayland()
	if mode == config.WaylandYes || mode == config.WaylandNo {
		prev := mp.displayProto
		proto, need, _ := classifyProcessDisplay(d.proc, d.compositorStack, d.xwaylandPIDs, mp.identity.PID, mode)
		mp.displayProto = proto
		return proto != prev, need
	}

	// WaylandAuto: once detected as XWayland for this EXEC image, stay sticky unless Xwayland exited.
	if mp.displayProto == config.DisplayXWayland {
		if len(d.xwaylandPIDs) == 0 {
			mp.displayProto = config.DisplayWayland
			return true, false
		}
		return false, true
	}

	now := d.now()
	if !force && !mp.lastDisplayProbe.IsZero() && now.Sub(mp.lastDisplayProbe) < displayProbeMinInterval {
		return false, mp.displayProto == config.DisplayUnknown && len(d.xwaylandPIDs) > 0
	}
	mp.lastDisplayProbe = now

	prev := mp.displayProto
	proto, need, err := classifyProcessDisplay(d.proc, d.compositorStack, d.xwaylandPIDs, mp.identity.PID, mode)
	if err != nil {
		if !mp.displayProbeErrLogged {
			mp.displayProbeErrLogged = true
			d.logger.Warn("dispatcher: XWayland socket detection failed; failing safe to boost XWayland (verify CAP_DAC_READ_SEARCH)",
				"pid", mp.identity.PID,
				"comm", mp.identity.Comm,
				"profile", mp.profile.Name,
				"error", err,
			)
		}
	} else {
		mp.displayProbeErrLogged = false
	}
	mp.displayProto = proto
	return proto != prev, need
}

func sortedKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
