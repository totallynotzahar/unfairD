package compositor

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

// StackKind identifies the active desktop graphical session stack.
type StackKind string

const (
	StackNone    StackKind = "none"
	StackWayland StackKind = "wayland"
	StackX11     StackKind = "x11"
)

// TargetRole identifies which graphical daemon a process belongs to.
type TargetRole string

const (
	RoleKWinWayland TargetRole = "kwin_wayland"
	RoleXWayland    TargetRole = "Xwayland"
	RoleXorg        TargetRole = "Xorg"
	RoleKWinX11     TargetRole = "kwin_x11"
)

// DetectedProcess represents a discovered graphical stack daemon.
type DetectedProcess struct {
	PID  int        `json:"pid"`
	Role TargetRole `json:"role"`
	Comm string     `json:"comm"`
}

// StackInfo describes the detected compositor processes on the host.
type StackInfo struct {
	Kind      StackKind         `json:"kind"`
	Processes []DetectedProcess `json:"processes,omitempty"`
}

// XWaylandPIDs returns all discovered Xwayland PIDs in the stack sorted ascending.
func (s StackInfo) XWaylandPIDs() []int {
	var pids []int
	for _, p := range s.Processes {
		if p.Role == RoleXWayland {
			pids = append(pids, p.PID)
		}
	}
	slices.Sort(pids)
	return pids
}

// SavedThread records the pre-boost scheduling state of a single compositor TID.
type SavedThread struct {
	PID        int              `json:"pid"`
	TID        int              `json:"tid"`
	Role       TargetRole       `json:"role"`
	Scheduler  config.Scheduler `json:"scheduler"`
	RTPriority int              `json:"rt_priority"`
	Nice       int              `json:"nice"`
}

// BoostRequest describes the desired compositor boost state calculated by the dispatcher.
type BoostRequest struct {
	// MaxRT is the highest active RT priority requesting compositor_boost (0 for non-RT boost).
	MaxRT int `json:"max_rt"`
	// NeedBoost must be true whenever at least one active workload (RT or opt-in SCHED_OTHER)
	// requests compositor boost. When false, EnsureBoost restores any active boost cleanly.
	NeedBoost bool `json:"need_boost"`
	// NeedXWayland must be true ONLY when at least one boosted workload is an XWayland client
	// (detected via NETLINK_SOCK_DIAG or forced via profile `wayland: "no"`).
	// When false on a Wayland stack, Xwayland threads are never boosted and any previously
	// boosted Xwayland threads are restored immediately from snapshot.
	NeedXWayland bool `json:"need_xwayland"`
}

// State is a read-only status snapshot exposed to CLI/IPC.
type State struct {
	Enabled            bool             `json:"enabled"`
	Boosted            bool             `json:"boosted"`
	XWaylandBoosted    bool             `json:"xwayland_boosted"`
	Stack              StackKind        `json:"stack"`
	Scheduler          config.Scheduler `json:"scheduler,omitempty"`
	CurrentMaxRT       int              `json:"current_max_rt"`
	CompositorPrio     int              `json:"compositor_prio"`
	XWaylandPrio       int              `json:"xwayland_prio"`
	CompositorTIDCount int              `json:"compositor_tid_count,omitempty"`
	XWaylandTIDCount   int              `json:"xwayland_tid_count,omitempty"`
	BoostedTIDCount    int              `json:"boosted_tid_count"`
}

// DetectStack inspects a process list and identifies Wayland (kwin_wayland + Xwayland)
// or X11 (Xorg + kwin_x11) graphical stack daemons.
func DetectStack(procs []config.ProcessIdentity) StackInfo {
	var waylandProcs []DetectedProcess
	var x11Procs []DetectedProcess
	hasKWinWayland := false
	hasX11 := false

	for _, p := range procs {
		role, ok := ClassifyProcess(p)
		if !ok {
			continue
		}
		dp := DetectedProcess{PID: p.PID, Role: role, Comm: p.Comm}
		switch role {
		case RoleKWinWayland:
			hasKWinWayland = true
			waylandProcs = append(waylandProcs, dp)
		case RoleXWayland:
			waylandProcs = append(waylandProcs, dp)
		case RoleXorg, RoleKWinX11:
			hasX11 = true
			x11Procs = append(x11Procs, dp)
		}
	}

	if hasKWinWayland {
		return StackInfo{Kind: StackWayland, Processes: waylandProcs}
	}
	if hasX11 {
		return StackInfo{Kind: StackX11, Processes: x11Procs}
	}
	return StackInfo{Kind: StackNone}
}

// ClassifyProcess identifies whether p is a managed compositor stack daemon
// (kwin_wayland, Xwayland, Xorg, or kwin_x11), explicitly excluding wrappers.
func ClassifyProcess(p config.ProcessIdentity) (TargetRole, bool) {
	comm := strings.TrimSpace(p.Comm)
	exeBase := strings.TrimSuffix(filepath.Base(p.Exe), " (deleted)")
	cmdLower := strings.ToLower(p.Cmdline)

	// Explicitly exclude kwin_wayland_wrapper (never boost the wrapper).
	if strings.Contains(strings.ToLower(comm), "wrapper") ||
		strings.Contains(strings.ToLower(exeBase), "wrapper") ||
		strings.Contains(cmdLower, "kwin_wayland_wrapper") {
		return "", false
	}

	if comm == "kwin_wayland" || exeBase == "kwin_wayland" {
		return RoleKWinWayland, true
	}
	if comm == "Xwayland" || exeBase == "Xwayland" {
		return RoleXWayland, true
	}
	if comm == "Xorg" || exeBase == "Xorg" {
		return RoleXorg, true
	}
	if comm == "kwin_x11" || exeBase == "kwin_x11" {
		return RoleKWinX11, true
	}
	return "", false
}

// Manager implements the Compositor State Machine ("Consumer > Producer").
// Invariants:
//   - Never uses worker protected_threads (RespectProtected is always false).
//   - For kwin_wayland, boosts ONLY already-existing native SCHED_RR threads
//     (never touches SCHED_OTHER, SCHED_BATCH, or SCHED_FIFO threads).
//   - For Xwayland on Wayland, boosts ONLY when req.NeedXWayland is true (and excludes
//     Mesa background workers :sh*, :disk$*, :traceq*, llvmpipe-*). When NeedXWayland
//     drops to false while Wayland workloads stay active, Xwayland is restored immediately.
//   - Caps priority strictly at cfg.MaxPriority (default 45, always <= 49 < IRQ FF 50).
//   - Snapshots original per-TID state before first modification and restores strictly from snapshot.
type Manager struct {
	mu       sync.Mutex
	cfg      config.CompositorConfig
	proc     procfs.Reader
	enforcer *enforcer.Enforcer

	boosted      bool
	xwayBoosted  bool
	lastStack    StackKind
	currentMaxRT int
	compPrio     int
	xwayPrio     int
	snapshots    map[int]SavedThread // keyed by TID
}

// NewManager creates a Compositor State Machine manager.
func NewManager(cfg config.CompositorConfig, proc procfs.Reader, enf *enforcer.Enforcer) *Manager {
	return &Manager{
		cfg:       cfg,
		proc:      proc,
		enforcer:  enf,
		lastStack: StackNone,
		snapshots: make(map[int]SavedThread),
	}
}

// UpdateConfig updates compositor settings (e.g. on config reload).
func (m *Manager) UpdateConfig(cfg config.CompositorConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
}

// Status returns the current state snapshot of the compositor manager.
func (m *Manager) Status() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	sched := m.cfg.Scheduler
	if sched == "" {
		sched = config.SchedRR
	}
	compTIDs := 0
	xwayTIDs := 0
	for _, snap := range m.snapshots {
		switch snap.Role {
		case RoleKWinWayland, RoleXorg:
			compTIDs++
		case RoleXWayland, RoleKWinX11:
			xwayTIDs++
		}
	}
	return State{
		Enabled:            m.cfg.IsEnabled(),
		Boosted:            m.boosted,
		XWaylandBoosted:    m.xwayBoosted,
		Stack:              m.lastStack,
		Scheduler:          sched,
		CurrentMaxRT:       m.currentMaxRT,
		CompositorPrio:     m.compPrio,
		XWaylandPrio:       m.xwayPrio,
		CompositorTIDCount: compTIDs,
		XWaylandTIDCount:   xwayTIDs,
		BoostedTIDCount:    len(m.snapshots),
	}
}

// EnsureBoost raises (or adjusts) compositor thread priorities according to the configured ladder:
//
//	P_comp = min(max_priority, maxRT + step)           (>= 2 even when maxRT == 0)
//	P_xway = min(max_priority, maxRT + xwayland_step)  (>= 1 even when maxRT == 0, only if NeedXWayland)
//
// Must be called synchronously BEFORE any target workload enters RT.
func (m *Manager) EnsureBoost(req BoostRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.cfg.IsEnabled() || !req.NeedBoost {
		return m.restoreLocked()
	}

	maxRT := req.MaxRT
	if maxRT < 0 {
		maxRT = 0
	}

	procs, err := m.proc.ListProcesses()
	if err != nil {
		return fmt.Errorf("compositor: scan processes: %w", err)
	}
	stack := DetectStack(procs)
	m.lastStack = stack.Kind
	if stack.Kind == StackNone {
		return nil
	}

	compPrio := clampPrio(maxRT+m.cfg.Step, m.cfg.MaxPriority)
	xwayPrio := clampPrio(maxRT+m.cfg.XWaylandStep, m.cfg.MaxPriority)
	sched := m.cfg.Scheduler
	if sched == "" {
		sched = config.SchedRR
	}

	var firstErr error
	// If no active boosted workload needs XWayland anymore, restore previously boosted
	// Xwayland threads immediately from their per-TID snapshots while keeping kwin_wayland boosted.
	if stack.Kind == StackWayland && !req.NeedXWayland {
		if err := m.restoreRoleLocked(RoleXWayland); err != nil {
			firstErr = err
		}
	}

	for _, dp := range stack.Processes {
		if stack.Kind == StackWayland && dp.Role == RoleXWayland && !req.NeedXWayland {
			continue
		}

		stats, err := m.proc.ListThreadStats(dp.PID)
		if err != nil {
			if procfs.IsNotExist(err) {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		targetPrio := compPrio
		if dp.Role == RoleXWayland || dp.Role == RoleKWinX11 {
			targetPrio = xwayPrio
		}

		for _, st := range stats {
			if !m.shouldManageThread(dp.Role, st) {
				continue
			}

			snap, exists := m.snapshots[st.TID]
			if !exists {
				// Never touch or downgrade a native RT thread that is already at or above targetPrio
				// under the desired RT scheduler (e.g. native kwin RR 2 when non-RT boost targets RR 2).
				if st.Scheduler == sched && st.RTPriority >= targetPrio {
					continue
				}
				snap = SavedThread{
					PID:        dp.PID,
					TID:        st.TID,
					Role:       dp.Role,
					Scheduler:  st.Scheduler,
					RTPriority: st.RTPriority,
					Nice:       st.Nice,
				}
				m.snapshots[st.TID] = snap
			}

			// Never downgrade below the thread's original native RT priority baseline,
			// while still allowing clean step-downs from a previously higher boost level.
			desiredPrio := targetPrio
			if snap.Scheduler.IsRT() && snap.RTPriority > desiredPrio {
				desiredPrio = snap.RTPriority
			}
			if st.Scheduler == sched && st.RTPriority == desiredPrio {
				continue
			}

			_, err := m.enforcer.ApplyThread(st, enforcer.ApplyTarget{
				Scheduler:        sched,
				Priority:         desiredPrio,
				RespectProtected: false, // Worker protected_threads NEVER apply to compositor/manager.
			})
			if err != nil && !procfs.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
		}
	}

	hasXWaySnap := false
	for _, snap := range m.snapshots {
		if snap.Role == RoleXWayland {
			hasXWaySnap = true
			break
		}
	}

	if len(m.snapshots) > 0 {
		m.boosted = true
		m.currentMaxRT = maxRT
		m.compPrio = compPrio
		if stack.Kind == StackWayland {
			m.xwayBoosted = hasXWaySnap
			if hasXWaySnap {
				m.xwayPrio = xwayPrio
			} else {
				m.xwayPrio = 0
			}
		} else {
			m.xwayBoosted = false
			m.xwayPrio = xwayPrio
		}
	} else {
		m.boosted = false
		m.xwayBoosted = false
		m.currentMaxRT = 0
		m.compPrio = 0
		m.xwayPrio = 0
	}

	return firstErr
}

// Restore reverts every snapshotted compositor TID back to its exact original
// (Scheduler, RTPriority, Nice) recorded before boost.
// Must be called synchronously AFTER all RT workloads have been reverted to SCHED_OTHER.
func (m *Manager) Restore() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.restoreLocked()
}

func (m *Manager) restoreLocked() error {
	if !m.boosted && len(m.snapshots) == 0 {
		return nil
	}

	tids := make([]int, 0, len(m.snapshots))
	for tid := range m.snapshots {
		tids = append(tids, tid)
	}
	slices.Sort(tids)

	firstErr := m.restoreTIDsLocked(tids)

	m.snapshots = make(map[int]SavedThread)
	m.boosted = false
	m.xwayBoosted = false
	m.currentMaxRT = 0
	m.compPrio = 0
	m.xwayPrio = 0

	return firstErr
}

func (m *Manager) restoreRoleLocked(role TargetRole) error {
	var tids []int
	for tid, snap := range m.snapshots {
		if snap.Role == role {
			tids = append(tids, tid)
		}
	}
	if len(tids) == 0 {
		return nil
	}
	slices.Sort(tids)

	firstErr := m.restoreTIDsLocked(tids)
	for _, tid := range tids {
		delete(m.snapshots, tid)
	}
	if role == RoleXWayland {
		m.xwayBoosted = false
		m.xwayPrio = 0
	}
	return firstErr
}

func (m *Manager) restoreTIDsLocked(tids []int) error {
	var firstErr error
	for _, tid := range tids {
		snap := m.snapshots[tid]
		cur, err := m.proc.ReadThreadStat(snap.PID, snap.TID)
		if err != nil {
			if procfs.IsNotExist(err) {
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}

		_, err = m.enforcer.ApplyThread(cur, enforcer.ApplyTarget{
			Scheduler:        snap.Scheduler,
			Priority:         snap.RTPriority,
			Nice:             snap.Nice,
			RespectProtected: false, // Always restore regardless of worker protected_threads.
		})
		if err != nil && !procfs.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// shouldManageThread enforces the per-role thread selection policy:
//   - kwin_wayland: ONLY its already-existing native SCHED_RR threads (never SCHED_OTHER or SCHED_BATCH).
//   - Xwayland / Xorg / kwin_x11: ONLY their latency-critical working SCHED_OTHER threads (e.g. main
//     thread and :gdrv0 GPU submit, or already-snapshotted TIDs on a ladder update); ignores SCHED_BATCH,
//     native RT threads, and heavy Mesa background workers (:sh0/:shlo0 shader compilers, :disk$, :traceq, llvmpipe).
func (m *Manager) shouldManageThread(role TargetRole, st procfs.ThreadStat) bool {
	if prev, alreadyManaged := m.snapshots[st.TID]; alreadyManaged && prev.Role == role {
		return true
	}

	switch role {
	case RoleKWinWayland:
		return st.Scheduler == config.SchedRR
	case RoleXWayland, RoleXorg, RoleKWinX11:
		if st.Scheduler != config.SchedOther {
			return false
		}
		return !isNonCriticalGraphicsWorker(st.Comm)
	default:
		return false
	}
}

// isNonCriticalGraphicsWorker reports whether a thread comm belongs to a heavy background
// Mesa/driver worker (shader compilation :sh0/:shlo0/:shader, disk cache :disk$0, trace :traceq0,
// llvmpipe software rasterizer workers) that must not be promoted to RT.
func isNonCriticalGraphicsWorker(comm string) bool {
	if strings.HasPrefix(comm, "llvmpipe-") {
		return true
	}
	idx := strings.LastIndexByte(comm, ':')
	if idx < 0 || idx+1 >= len(comm) {
		return false
	}
	suffix := comm[idx+1:]
	return strings.HasPrefix(suffix, "sh") ||
		strings.HasPrefix(suffix, "disk$") ||
		strings.HasPrefix(suffix, "traceq")
}

func clampPrio(prio, maxPrio int) int {
	if maxPrio <= 0 || maxPrio > config.MaxSafeCompPrio {
		maxPrio = 45
	}
	if prio < 1 {
		return 1
	}
	if prio > maxPrio {
		return maxPrio
	}
	return prio
}
