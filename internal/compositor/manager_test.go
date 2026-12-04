package compositor

import (
	"fmt"
	"slices"
	"syscall"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

type recordedOp struct {
	Op       string
	TID      int
	Policy   uint32
	Priority int
	Nice     int
}

// statefulMockSys updates the mockProc thread stats in-place so multi-step
// EnsureBoost -> EnsureBoost(higher) -> Restore sequences behave realistically.
type statefulMockEnv struct {
	procs   []config.ProcessIdentity
	threads map[int][]procfs.ThreadStat
	ops     []recordedOp
}

func (e *statefulMockEnv) ReadProcess(pid int) (config.ProcessIdentity, error) {
	for _, p := range e.procs {
		if p.PID == pid {
			return p, nil
		}
	}
	return config.ProcessIdentity{}, syscall.ESRCH
}

func (e *statefulMockEnv) ListProcesses() ([]config.ProcessIdentity, error) {
	return slices.Clone(e.procs), nil
}

func (e *statefulMockEnv) ListThreads(pid int) ([]int, error) {
	stats, ok := e.threads[pid]
	if !ok {
		return nil, syscall.ESRCH
	}
	tids := make([]int, 0, len(stats))
	for _, s := range stats {
		tids = append(tids, s.TID)
	}
	return tids, nil
}

func (e *statefulMockEnv) ReadThreadStat(pid, tid int) (procfs.ThreadStat, error) {
	for _, s := range e.threads[pid] {
		if s.TID == tid {
			return s, nil
		}
	}
	return procfs.ThreadStat{}, syscall.ESRCH
}

func (e *statefulMockEnv) ListThreadStats(pid int) ([]procfs.ThreadStat, error) {
	stats, ok := e.threads[pid]
	if !ok {
		return nil, syscall.ESRCH
	}
	return slices.Clone(stats), nil
}

func (e *statefulMockEnv) SetScheduler(tid int, policy uint32, priority int) error {
	e.ops = append(e.ops, recordedOp{Op: "setscheduler", TID: tid, Policy: policy, Priority: priority})
	sched, _ := procfs.LinuxPolicyToScheduler(policy)
	for pid, list := range e.threads {
		for i := range list {
			if list[i].TID == tid {
				list[i].PolicyRaw = policy
				list[i].Scheduler = sched
				list[i].RTPriority = priority
				e.threads[pid] = list
				return nil
			}
		}
	}
	return syscall.ESRCH
}

func (e *statefulMockEnv) SetPriority(tid int, nice int) error {
	e.ops = append(e.ops, recordedOp{Op: "setpriority", TID: tid, Nice: nice})
	for pid, list := range e.threads {
		for i := range list {
			if list[i].TID == tid {
				list[i].Nice = nice
				e.threads[pid] = list
				return nil
			}
		}
	}
	return syscall.ESRCH
}

func (e *statefulMockEnv) GetAffinity(tid int) ([]int, error)   { return []int{0, 1}, nil }
func (e *statefulMockEnv) SetAffinity(tid int, cpus []int) error { return nil }
func (e *statefulMockEnv) GetRTTimeLimit(pid int) (enforcer.Rlimit, error) {
	return enforcer.Rlimit{Cur: enforcer.RlimInfinity, Max: enforcer.RlimInfinity}, nil
}
func (e *statefulMockEnv) SetRTTimeLimit(pid int, limit enforcer.Rlimit) error { return nil }

func defaultCompConfig() config.CompositorConfig {
	enabled := true
	return config.CompositorConfig{
		Enabled:      &enabled,
		Scheduler:    config.SchedRR,
		Step:         2,
		XWaylandStep: 1,
		MaxPriority:  45,
	}
}

func TestWaylandBoostsOnlyNativeRRThreadsAndBypassesProtectedThreads(t *testing.T) {
	env := &statefulMockEnv{
		procs: []config.ProcessIdentity{
			{PID: 100, Comm: "kwin_wayland_wrapper", Exe: "/usr/bin/kwin_wayland_wrapper", Cmdline: "/usr/bin/kwin_wayland_wrapper"},
			{PID: 101, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland", Cmdline: "/usr/bin/kwin_wayland --drm"},
			{PID: 102, Comm: "Xwayland", Exe: "/usr/bin/Xwayland", Cmdline: "/usr/bin/Xwayland :0"},
		},
		threads: map[int][]procfs.ThreadStat{
			// Wrapper must be ignored completely.
			100: {
				{PID: 100, TID: 100, Comm: "kwin_wayland_wr", Scheduler: config.SchedRR, RTPriority: 1},
			},
			101: {
				// Native RR:1 compositor thread -> MUST be boosted.
				{PID: 101, TID: 1010, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 1},
				// Native RR:2 thread (matches worker protected_threads RR:2!) -> MUST STILL be boosted by compositor/manager!
				{PID: 101, TID: 1011, Comm: "kwin_input", Scheduler: config.SchedRR, RTPriority: 2},
				// Regular SCHED_OTHER thread -> MUST NOT be touched!
				{PID: 101, TID: 1012, Comm: "kwin_dbus", Scheduler: config.SchedOther, Nice: 0},
				// Shader SCHED_BATCH thread -> MUST NOT be touched!
				{PID: 101, TID: 1013, Comm: "shader_c:sh0", Scheduler: config.SchedBatch, Nice: 19},
			},
			102: {
				// Xwayland main working OTHER thread (nice -12) -> MUST be boosted to RR and restored to OTHER -12.
				{PID: 102, TID: 1020, Comm: "Xwayland", Scheduler: config.SchedOther, Nice: -12},
				// Xwayland GPU submit OTHER thread -> MUST be boosted to RR and restored to OTHER 0.
				{PID: 102, TID: 1022, Comm: "Xwayland:gdrv0", Scheduler: config.SchedOther, Nice: 0},
				// Xwayland shader compiler OTHER thread -> MUST NOT be touched!
				{PID: 102, TID: 1023, Comm: "Xwayland:sh0", Scheduler: config.SchedOther, Nice: 0},
				// Xwayland shader disk cache BATCH thread -> MUST NOT be touched.
				{PID: 102, TID: 1021, Comm: "Xwaylan:disk$0", Scheduler: config.SchedBatch, Nice: 19},
			},
		},
	}

	// Note: Enforcer has default protected_threads including RR:2.
	enf := enforcer.New(env, env)
	mgr := NewManager(defaultCompConfig(), env, enf)

	// Step 1: Boost for XWayland game at FF 1 -> kwin_wayland RR 3, Xwayland RR 2.
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 1, NeedBoost: true, NeedXWayland: true}); err != nil {
		t.Fatalf("EnsureBoost(1, xwayland): %v", err)
	}

	st := mgr.Status()
	if !st.Boosted || !st.XWaylandBoosted || st.Stack != StackWayland || st.CompositorPrio != 3 || st.XWaylandPrio != 2 || st.BoostedTIDCount != 4 {
		t.Fatalf("unexpected state after EnsureBoost(1): %+v", st)
	}

	// Verify kwin_wayland OTHER(1012), BATCH(1013), wrapper(100), Xwayland BATCH(1021) and shader OTHER(1023) were NEVER touched.
	for _, op := range env.ops {
		if op.TID == 100 || op.TID == 1012 || op.TID == 1013 || op.TID == 1021 || op.TID == 1023 {
			t.Fatalf("forbidden TID %d was modified: %+v", op.TID, op)
		}
	}

	// Verify boosted threads are at expected priorities.
	assertThread(t, env, 101, 1010, config.SchedRR, 3, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 3, 0)
	assertThread(t, env, 102, 1020, config.SchedRR, 2, -12)
	assertThread(t, env, 102, 1022, config.SchedRR, 2, 0)
	assertThread(t, env, 102, 1023, config.SchedOther, 0, 0)

	// Step 2: Ladder clamp test — RT task at priority 44 -> must clamp at 45 (below IRQ FF 50).
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 44, NeedBoost: true, NeedXWayland: true}); err != nil {
		t.Fatalf("EnsureBoost(44): %v", err)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 45, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 45, 0)
	assertThread(t, env, 102, 1020, config.SchedRR, 45, -12)
	assertThread(t, env, 102, 1022, config.SchedRR, 45, 0)

	// Step 3: Restore -> must revert strictly to ORIGINAL pre-boost snapshot (NOT intermediate RR 3 / RR 2!).
	env.ops = nil
	if err := mgr.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if mgr.Status().Boosted || mgr.Status().BoostedTIDCount != 0 {
		t.Fatalf("expected unboosted state after Restore, got %+v", mgr.Status())
	}

	assertThread(t, env, 101, 1010, config.SchedRR, 1, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 2, 0)
	assertThread(t, env, 102, 1020, config.SchedOther, 0, -12)
	assertThread(t, env, 102, 1022, config.SchedOther, 0, 0)

	// Verify Xwayland (TID 1020) was restored with strict order:
	// setscheduler(1020, SCHED_NORMAL without SCHED_RESET_ON_FORK, 0) BEFORE setpriority(1020, -12).
	var xwayOps []recordedOp
	for _, op := range env.ops {
		if op.TID == 1020 {
			xwayOps = append(xwayOps, op)
		}
	}
	if len(xwayOps) != 2 ||
		xwayOps[0].Op != "setscheduler" || xwayOps[0].Policy != procfs.SchedNormal || xwayOps[0].Priority != 0 ||
		xwayOps[1].Op != "setpriority" || xwayOps[1].Nice != -12 {
		t.Fatalf("Xwayland restore order violation: %+v", xwayOps)
	}
}

func TestX11BoostAndRestore(t *testing.T) {
	env := &statefulMockEnv{
		procs: []config.ProcessIdentity{
			{PID: 200, Comm: "Xorg", Exe: "/usr/lib/Xorg", Cmdline: "/usr/lib/Xorg :0"},
			{PID: 201, Comm: "kwin_x11", Exe: "/usr/bin/kwin_x11", Cmdline: "/usr/bin/kwin_x11"},
		},
		threads: map[int][]procfs.ThreadStat{
			200: {
				{PID: 200, TID: 2000, Comm: "Xorg", Scheduler: config.SchedOther, Nice: 0},
				{PID: 200, TID: 2002, Comm: "Xorg:gdrv0", Scheduler: config.SchedOther, Nice: 0},
				{PID: 200, TID: 2003, Comm: "Xorg:sh0", Scheduler: config.SchedOther, Nice: 0},
				{PID: 200, TID: 2001, Comm: "Xorg:disk$0", Scheduler: config.SchedBatch, Nice: 19},
			},
			201: {
				{PID: 201, TID: 2010, Comm: "kwin_x11", Scheduler: config.SchedOther, Nice: -12},
			},
		},
	}

	enf := enforcer.New(env, env)
	mgr := NewManager(defaultCompConfig(), env, enf)

	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 10, NeedBoost: true}); err != nil {
		t.Fatalf("EnsureBoost(10): %v", err)
	}
	if mgr.Status().Stack != StackX11 {
		t.Fatalf("expected StackX11, got %s", mgr.Status().Stack)
	}
	assertThread(t, env, 200, 2000, config.SchedRR, 12, 0)
	assertThread(t, env, 200, 2002, config.SchedRR, 12, 0)
	assertThread(t, env, 200, 2003, config.SchedOther, 0, 0) // shader compiler untouched
	assertThread(t, env, 200, 2001, config.SchedBatch, 0, 19) // untouched
	assertThread(t, env, 201, 2010, config.SchedRR, 11, -12)

	if err := mgr.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	assertThread(t, env, 200, 2000, config.SchedOther, 0, 0)
	assertThread(t, env, 200, 2002, config.SchedOther, 0, 0)
	assertThread(t, env, 201, 2010, config.SchedOther, 0, -12)
}

func TestWaylandSelectiveXWaylandBoostAndPartialRestore(t *testing.T) {
	env := &statefulMockEnv{
		procs: []config.ProcessIdentity{
			{PID: 101, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland"},
			{PID: 102, Comm: "Xwayland", Exe: "/usr/bin/Xwayland"},
		},
		threads: map[int][]procfs.ThreadStat{
			101: {
				{PID: 101, TID: 1010, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 1},
				{PID: 101, TID: 1011, Comm: "kwin_input", Scheduler: config.SchedRR, RTPriority: 2},
				{PID: 101, TID: 1012, Comm: "kwin_dbus", Scheduler: config.SchedOther, Nice: 0},
			},
			102: {
				{PID: 102, TID: 1020, Comm: "Xwayland", Scheduler: config.SchedOther, Nice: -12},
				{PID: 102, TID: 1022, Comm: "Xwayland:gdrv0", Scheduler: config.SchedOther, Nice: 0},
				{PID: 102, TID: 1023, Comm: "Xwayland:sh0", Scheduler: config.SchedOther, Nice: 0},
			},
		},
	}

	enf := enforcer.New(env, env)
	mgr := NewManager(defaultCompConfig(), env, enf)

	// Phase 1: Native Wayland only (osu! FF 2 + Sunshine FF 3) -> kwin_wayland RR 5, Xwayland COMPLETELY UNTOUCHED!
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 3, NeedBoost: true, NeedXWayland: false}); err != nil {
		t.Fatalf("EnsureBoost(wayland-only): %v", err)
	}
	st := mgr.Status()
	if !st.Boosted || st.XWaylandBoosted || st.CompositorPrio != 5 || st.XWaylandPrio != 0 || st.BoostedTIDCount != 2 {
		t.Fatalf("unexpected wayland-only state: %+v", st)
	}
	for _, op := range env.ops {
		if op.TID == 1020 || op.TID == 1022 || op.TID == 1023 {
			t.Fatalf("Xwayland TID %d must NOT be touched for native Wayland workloads: %+v", op.TID, op)
		}
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 5, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 5, 0)
	assertThread(t, env, 102, 1020, config.SchedOther, 0, -12)

	// Phase 2: XWayland game joins alongside Sunshine (MaxRT=3, NeedXWayland=true) -> kwin RR 5, Xwayland RR 4.
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 3, NeedBoost: true, NeedXWayland: true}); err != nil {
		t.Fatalf("EnsureBoost(+xwayland): %v", err)
	}
	st = mgr.Status()
	if !st.Boosted || !st.XWaylandBoosted || st.CompositorPrio != 5 || st.XWaylandPrio != 4 || st.BoostedTIDCount != 4 {
		t.Fatalf("unexpected +xwayland state: %+v", st)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 5, 0)
	assertThread(t, env, 102, 1020, config.SchedRR, 4, -12)
	assertThread(t, env, 102, 1022, config.SchedRR, 4, 0)
	assertThread(t, env, 102, 1023, config.SchedOther, 0, 0) // shader compiler untouched

	// Phase 3: XWayland game exits while Sunshine/osu! stay active -> Xwayland IMMEDIATELY restored, kwin stays RR 5!
	env.ops = nil
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 3, NeedBoost: true, NeedXWayland: false}); err != nil {
		t.Fatalf("EnsureBoost(partial-restore): %v", err)
	}
	st = mgr.Status()
	if !st.Boosted || st.XWaylandBoosted || st.CompositorPrio != 5 || st.XWaylandPrio != 0 || st.BoostedTIDCount != 2 {
		t.Fatalf("unexpected state after partial Xwayland restore: %+v", st)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 5, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 5, 0)
	assertThread(t, env, 102, 1020, config.SchedOther, 0, -12)
	assertThread(t, env, 102, 1022, config.SchedOther, 0, 0)

	// Phase 4: Full restore reverts kwin_wayland back to native RR 1 / RR 2.
	if err := mgr.Restore(); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 1, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 2, 0)
}

func TestSchedOtherNonRTCompositorBoostAndStepDown(t *testing.T) {
	env := &statefulMockEnv{
		procs: []config.ProcessIdentity{
			{PID: 101, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland"},
			{PID: 102, Comm: "Xwayland", Exe: "/usr/bin/Xwayland"},
		},
		threads: map[int][]procfs.ThreadStat{
			101: {
				{PID: 101, TID: 1010, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 1},
				{PID: 101, TID: 1011, Comm: "kwin_input", Scheduler: config.SchedRR, RTPriority: 2},
			},
			102: {
				{PID: 102, TID: 1020, Comm: "Xwayland", Scheduler: config.SchedOther, Nice: 0},
			},
		},
	}

	enf := enforcer.New(env, env)
	mgr := NewManager(defaultCompConfig(), env, enf)

	// Non-RT XWayland game (MaxRT=0, NeedBoost=true, NeedXWayland=true):
	// kwin_wayland RR 1 -> RR 2; native kwin_input RR 2 stays RR 2 (untouched); Xwayland OTHER 0 -> RR 1.
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 0, NeedBoost: true, NeedXWayland: true}); err != nil {
		t.Fatalf("EnsureBoost(non-RT): %v", err)
	}
	st := mgr.Status()
	if !st.Boosted || !st.XWaylandBoosted || st.CurrentMaxRT != 0 || st.CompositorPrio != 2 || st.XWaylandPrio != 1 {
		t.Fatalf("unexpected non-RT boost state: %+v", st)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 2, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 2, 0)
	assertThread(t, env, 102, 1020, config.SchedRR, 1, 0)

	// Step up to RT (MaxRT=1 -> kwin RR 3, Xwayland RR 2) then step back down to non-RT (MaxRT=0):
	// kwin_input (baseline RR 2) MUST step back down from RR 3 -> RR 2 cleanly!
	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 1, NeedBoost: true, NeedXWayland: true}); err != nil {
		t.Fatalf("EnsureBoost(RT=1): %v", err)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 3, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 3, 0)
	assertThread(t, env, 102, 1020, config.SchedRR, 2, 0)

	if err := mgr.EnsureBoost(BoostRequest{MaxRT: 0, NeedBoost: true, NeedXWayland: true}); err != nil {
		t.Fatalf("EnsureBoost(step-down to 0): %v", err)
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 2, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 2, 0)
	assertThread(t, env, 102, 1020, config.SchedRR, 1, 0)

	// NeedBoost=false triggers clean full restore.
	if err := mgr.EnsureBoost(BoostRequest{NeedBoost: false}); err != nil {
		t.Fatalf("EnsureBoost(false): %v", err)
	}
	if mgr.Status().Boosted || mgr.Status().XWaylandBoosted {
		t.Fatalf("expected unboosted after NeedBoost=false, got %+v", mgr.Status())
	}
	assertThread(t, env, 101, 1010, config.SchedRR, 1, 0)
	assertThread(t, env, 101, 1011, config.SchedRR, 2, 0)
	assertThread(t, env, 102, 1020, config.SchedOther, 0, 0)
}

func assertThread(t *testing.T, env *statefulMockEnv, pid, tid int, wantSched config.Scheduler, wantRT, wantNice int) {
	t.Helper()
	st, err := env.ReadThreadStat(pid, tid)
	if err != nil {
		t.Fatalf("ReadThreadStat(%d,%d): %v", pid, tid, err)
	}
	if st.Scheduler != wantSched || st.RTPriority != wantRT || (wantSched == config.SchedOther && st.Nice != wantNice) {
		t.Fatalf("tid=%d: got (%s rt=%d nice=%d), want (%s rt=%d nice=%d)",
			tid, st.Scheduler, st.RTPriority, st.Nice, wantSched, wantRT, wantNice)
	}
	_ = fmt.Sprintf("ok")
}
