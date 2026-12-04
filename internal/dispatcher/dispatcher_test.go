package dispatcher

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/sensors"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

// --- Stateful Mock Environment (no real syscalls) ---

type syscallRecord struct {
	Op       string // "SetScheduler", "SetPriority", "SetAffinity", "SetRTTimeLimit"
	TID      int
	PID      int
	Policy   uint32
	Priority int
	Nice     int
	CPUs     []int
	Limit    enforcer.Rlimit
}

func (r syscallRecord) String() string {
	switch r.Op {
	case "SetScheduler":
		return fmt.Sprintf("SetScheduler(tid=%d, policy=0x%x, prio=%d)", r.TID, r.Policy, r.Priority)
	case "SetPriority":
		return fmt.Sprintf("SetPriority(tid=%d, nice=%d)", r.TID, r.Nice)
	case "SetAffinity":
		return fmt.Sprintf("SetAffinity(tid=%d, cpus=%v)", r.TID, r.CPUs)
	case "SetRTTimeLimit":
		return fmt.Sprintf("SetRTTimeLimit(pid=%d, cur=%d, max=%d)", r.PID, r.Limit.Cur, r.Limit.Max)
	default:
		return r.Op
	}
}

type fakeSystem struct {
	mu         sync.Mutex
	procs      map[int]config.ProcessIdentity
	threads    map[int][]procfs.ThreadStat
	affinities map[int][]int
	rlimits    map[int]enforcer.Rlimit
	ages       map[int]time.Duration
	gamemode   map[int]procfs.GamemodeDetection
	defaultCPU []int
	log        []syscallRecord
}

func newFakeSystem(allCPUs []int) *fakeSystem {
	return &fakeSystem{
		procs:      make(map[int]config.ProcessIdentity),
		threads:    make(map[int][]procfs.ThreadStat),
		affinities: make(map[int][]int),
		rlimits:    make(map[int]enforcer.Rlimit),
		ages:       make(map[int]time.Duration),
		gamemode:   make(map[int]procfs.GamemodeDetection),
		defaultCPU: slices.Clone(allCPUs),
	}
}

func (f *fakeSystem) setGamemode(pid int, det procfs.GamemodeDetection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !det.Detected {
		delete(f.gamemode, pid)
		return
	}
	f.gamemode[pid] = det
}

func (f *fakeSystem) DetectGamemode(pid int) (procfs.GamemodeDetection, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gamemode[pid], nil
}

func (f *fakeSystem) addProcess(id config.ProcessIdentity, threads []procfs.ThreadStat) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.procs[id.PID] = id
	f.threads[id.PID] = slices.Clone(threads)
	for _, st := range threads {
		if _, ok := f.affinities[st.TID]; !ok {
			f.affinities[st.TID] = slices.Clone(f.defaultCPU)
		}
	}
}

func (f *fakeSystem) addThread(pid int, st procfs.ThreadStat) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.threads[pid] = append(f.threads[pid], st)
	if _, ok := f.affinities[st.TID]; !ok {
		f.affinities[st.TID] = slices.Clone(f.defaultCPU)
	}
}

func (f *fakeSystem) removeProcess(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.procs, pid)
	delete(f.threads, pid)
}

func (f *fakeSystem) clearLog() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = nil
}

func (f *fakeSystem) records() []syscallRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeSystem) threadState(pid, tid int) (procfs.ThreadStat, []int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range f.threads[pid] {
		if st.TID == tid {
			return st, slices.Clone(f.affinities[tid]), true
		}
	}
	return procfs.ThreadStat{}, nil, false
}

// procfs.Reader implementation.
func (f *fakeSystem) ReadProcess(pid int) (config.ProcessIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.procs[pid]
	if !ok {
		return config.ProcessIdentity{}, os.ErrNotExist
	}
	return id, nil
}

func (f *fakeSystem) ListProcesses() ([]config.ProcessIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]config.ProcessIdentity, 0, len(f.procs))
	for _, p := range f.procs {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b config.ProcessIdentity) int { return a.PID - b.PID })
	return out, nil
}

func (f *fakeSystem) ListThreads(pid int) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list, ok := f.threads[pid]
	if !ok {
		return nil, os.ErrNotExist
	}
	out := make([]int, 0, len(list))
	for _, st := range list {
		out = append(out, st.TID)
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeSystem) ReadThreadStat(pid, tid int) (procfs.ThreadStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range f.threads[pid] {
		if st.TID == tid {
			return st, nil
		}
	}
	return procfs.ThreadStat{}, os.ErrNotExist
}

func (f *fakeSystem) ListThreadStats(pid int) ([]procfs.ThreadStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	list, ok := f.threads[pid]
	if !ok {
		return nil, os.ErrNotExist
	}
	return slices.Clone(list), nil
}

// enforcer.SyscallOps implementation.
func (f *fakeSystem) SetScheduler(tid int, policy uint32, priority int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, syscallRecord{
		Op:       "SetScheduler",
		TID:      tid,
		Policy:   policy,
		Priority: priority,
	})
	sched, _ := procfs.LinuxPolicyToScheduler(policy)
	for pid, list := range f.threads {
		for i := range list {
			if list[i].TID == tid {
				list[i].Scheduler = sched
				list[i].PolicyRaw = policy
				list[i].RTPriority = priority
			}
		}
		f.threads[pid] = list
	}
	return nil
}

func (f *fakeSystem) SetPriority(tid int, nice int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, syscallRecord{
		Op:   "SetPriority",
		TID:  tid,
		Nice: nice,
	})
	for pid, list := range f.threads {
		for i := range list {
			if list[i].TID == tid {
				list[i].Nice = nice
			}
		}
		f.threads[pid] = list
	}
	return nil
}

func (f *fakeSystem) GetAffinity(tid int) ([]int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cpus, ok := f.affinities[tid]; ok {
		return slices.Clone(cpus), nil
	}
	return slices.Clone(f.defaultCPU), nil
}

func (f *fakeSystem) SetAffinity(tid int, cpus []int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, syscallRecord{
		Op:   "SetAffinity",
		TID:  tid,
		CPUs: slices.Clone(cpus),
	})
	f.affinities[tid] = slices.Clone(cpus)
	return nil
}

func (f *fakeSystem) GetRTTimeLimit(pid int) (enforcer.Rlimit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, alive := f.procs[pid]; !alive {
		return enforcer.Rlimit{}, os.ErrNotExist
	}
	if lim, ok := f.rlimits[pid]; ok {
		return lim, nil
	}
	return enforcer.Rlimit{Cur: enforcer.RlimInfinity, Max: enforcer.RlimInfinity}, nil
}

func (f *fakeSystem) SetRTTimeLimit(pid int, limit enforcer.Rlimit) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, alive := f.procs[pid]; !alive {
		return os.ErrNotExist
	}
	f.log = append(f.log, syscallRecord{
		Op:    "SetRTTimeLimit",
		PID:   pid,
		Limit: limit,
	})
	f.rlimits[pid] = limit
	return nil
}

func (f *fakeSystem) setInitialRTTimeLimit(pid int, limit enforcer.Rlimit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rlimits[pid] = limit
}

func (f *fakeSystem) setProcessAge(pid int, age time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ages[pid] = age
}

// procfs.AgeReader implementation.
func (f *fakeSystem) ProcessAge(pid int) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, alive := f.procs[pid]; !alive {
		return 0, os.ErrNotExist
	}
	if age, ok := f.ages[pid]; ok {
		return age, nil
	}
	return 0, nil
}

type fakeProcSource struct {
	ch chan sensors.ProcEvent
}

func newFakeProcSource() *fakeProcSource {
	return &fakeProcSource{ch: make(chan sensors.ProcEvent, 64)}
}

func (s *fakeProcSource) Run(ctx context.Context, out chan<- sensors.ProcEvent) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-s.ch:
			select {
			case out <- ev:
			case <-ctx.Done():
				return nil
			}
		}
	}
}

type fakePowerSource struct {
	mu      sync.Mutex
	current string
	ch      chan string
}

func newFakePowerSource(initial string) *fakePowerSource {
	return &fakePowerSource{
		current: initial,
		ch:      make(chan string, 16),
	}
}

func (p *fakePowerSource) CurrentProfile() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.current
}

func (p *fakePowerSource) Emit(prof string) {
	p.mu.Lock()
	p.current = prof
	p.mu.Unlock()
	p.ch <- prof
}

func (p *fakePowerSource) Run(ctx context.Context, out chan<- string) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case prof := <-p.ch:
			select {
			case out <- prof:
			case <-ctx.Done():
				return nil
			}
		}
	}
}

// --- Test Helpers ---

func loadTestConfig(t *testing.T) *config.GlobalConfig {
	t.Helper()
	dir := t.TempDir()
	profDir := filepath.Join(dir, "profiles", "defaults")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rootCfg := `{
  profiles_defaults_dir: "./profiles/defaults"
  profiles_user_dir: "./profiles/user"
  enabled_profiles: ["osu", "vpn"]
  compositor: {
    enabled: true
    scheduler: "RR"
    step: 5
    xwayland_step: 3
    max_priority: 45
  }
}`
	osuProf := `{
  name: "osu"
  priority_order: 10
  tags: ["game", "rt_sensitive"]
  worker_mode: "rolling"
  debounce_ms: 20
  resync_ms: 2000
  match: {
    comm_regex: "^osu!$"
  }
  general: {
    scheduler: "OTHER"
    nice: -10
    affinity: "all"
  }
  power_plans: {
    performance: {
      scheduler: "FIFO"
      priority: 1
      affinity: "p_cores_phys"
      compositor_boost: true
    }
  }
}`
	vpnProf := `{
  name: "vpn"
  priority_order: 20
  tags: ["vpn"]
  worker_mode: "oneshot"
  match: {
    comm_regex: "^sing-box$"
  }
  general: {
    scheduler: "OTHER"
    nice: -10
    affinity: "all"
  }
  overrides: [
    {
      when: { active_tags_any: ["game", "streaming"] }
      policy: { scheduler: "OTHER", nice: 0, affinity: "e_cores" }
      reason: "yield P-cores to active game"
    }
  ]
}`

	cfgPath := filepath.Join(dir, "config.hjson")
	if err := os.WriteFile(cfgPath, []byte(rootCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "osu.hjson"), []byte(osuProf), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "vpn.hjson"), []byte(vpnProf), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func testHybridTopology() *topology.Topology {
	return &topology.Topology{
		All:        []int{0, 1, 2, 3, 4, 5},
		PCoresAll:  []int{0, 1, 2, 3},
		PCoresPhys: []int{0, 2},
		ECores:     []int{4, 5},
		Hybrid:     true,
	}
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for: %s", desc)
}

func seedWaylandCompositor(sys *fakeSystem) {
	sys.addProcess(
		config.ProcessIdentity{PID: 100, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland"},
		[]procfs.ThreadStat{
			{PID: 100, TID: 101, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 2, PolicyRaw: procfs.SchedRR},
			{PID: 100, TID: 102, Comm: "kwin_bg", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)
	sys.addProcess(
		config.ProcessIdentity{PID: 200, Comm: "Xwayland", Exe: "/usr/bin/Xwayland"},
		[]procfs.ThreadStat{
			{PID: 200, TID: 201, Comm: "Xwayland", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)
}

func seedOsu(sys *fakeSystem) {
	sys.addProcess(
		config.ProcessIdentity{PID: 500, Comm: "osu!", Exe: "/opt/osu/osu!"},
		[]procfs.ThreadStat{
			{PID: 500, TID: 500, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
			// Protected PipeWire/audio FF:83 and SCHED_BATCH threads must NEVER be touched by worker.
			{PID: 500, TID: 501, Comm: "pw-data-loop", Scheduler: config.SchedFIFO, RTPriority: 83, PolicyRaw: procfs.SchedFIFO},
			{PID: 500, TID: 502, Comm: "shader-batch", Scheduler: config.SchedBatch, Nice: 5, PolicyRaw: procfs.SchedBatch},
		},
	)
	// Realistic PipeWire / rtkit-daemon 200ms RLIMIT_RTTIME on osu!.
	sys.setInitialRTTimeLimit(500, enforcer.Rlimit{Cur: 200_000, Max: 200_000})
}

// --- Integration Mock Tests ---

func TestLiveHotSwap_BalancedPerformanceBalanced_StrictOrder(t *testing.T) {
	cfg := loadTestConfig(t)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)
	seedOsu(sys)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("balanced")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()

	<-disp.Ready()

	// Verify balanced initial state: osu! is OTHER -10, compositor NOT boosted, protected threads untouched.
	st500, cpus500, _ := sys.threadState(500, 500)
	if st500.Scheduler != config.SchedOther || st500.Nice != -10 || !slices.Equal(cpus500, topo.All) {
		t.Fatalf("balanced osu! TID 500 = %+v cpus=%v, want OTHER -10 all", st500, cpus500)
	}
	if comp.Status().Boosted {
		t.Fatalf("compositor must NOT be boosted in balanced mode")
	}

	// --- Phase A: Live Hot-Swap balanced -> performance ---
	sys.clearLog()
	powerSrc.Emit("performance")

	waitUntil(t, 2*time.Second, "osu! promoted to FIFO 1 in performance", func() bool {
		st, _, _ := sys.threadState(500, 500)
		return st.Scheduler == config.SchedFIFO && st.RTPriority == 1
	})

	recs := sys.records()
	idxCompBoost := -1
	idxXwayBoost := -1
	idxOsuRaiseRlimit := -1
	idxOsuFIFO := -1
	wantRaised := enforcer.Rlimit{Cur: config.DefaultRTTimeLimitUS, Max: config.DefaultRTTimeLimitUS}
	for i, r := range recs {
		if r.TID == 102 {
			t.Fatalf("kwin_wayland SCHED_OTHER thread 102 MUST NEVER be touched: %+v", r)
		}
		if r.TID == 501 || r.TID == 502 {
			t.Fatalf("protected osu! thread %d MUST NEVER be touched: %+v", r.TID, r)
		}
		if r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 6 {
			idxCompBoost = i
		}
		if r.Op == "SetScheduler" && r.TID == 201 && r.Priority == 4 {
			idxXwayBoost = i
		}
		if r.Op == "SetRTTimeLimit" && r.PID == 500 && r.Limit == wantRaised {
			idxOsuRaiseRlimit = i
		}
		if r.Op == "SetScheduler" && r.TID == 500 && r.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) && r.Priority == 1 {
			idxOsuFIFO = i
		}
	}
	if idxCompBoost < 0 || idxXwayBoost < 0 || idxOsuRaiseRlimit < 0 || idxOsuFIFO < 0 {
		t.Fatalf("missing expected RT entry calls (comp=%d xway=%d rlimit=%d osu=%d), records=%v",
			idxCompBoost, idxXwayBoost, idxOsuRaiseRlimit, idxOsuFIFO, recs)
	}
	if idxCompBoost >= idxOsuFIFO || idxXwayBoost >= idxOsuFIFO {
		t.Fatalf("INVARIANT VIOLATION: compositor EnsureBoost (%d, %d) MUST complete strictly BEFORE osu! FIFO (%d); records=%v",
			idxCompBoost, idxXwayBoost, idxOsuFIFO, recs)
	}
	if idxOsuRaiseRlimit >= idxOsuFIFO {
		t.Fatalf("INVARIANT VIOLATION: raise RLIMIT_RTTIME (%d) MUST complete strictly BEFORE osu! FIFO (%d); records=%v",
			idxOsuRaiseRlimit, idxOsuFIFO, recs)
	}
	_, cpus500, _ = sys.threadState(500, 500)
	if !slices.Equal(cpus500, topo.PCoresPhys) {
		t.Fatalf("osu! affinity in performance = %v, want %v", cpus500, topo.PCoresPhys)
	}

	// --- Phase B: Live Hot-Swap performance -> balanced ---
	sys.clearLog()
	powerSrc.Emit("balanced")

	waitUntil(t, 2*time.Second, "compositor restored after performance -> balanced", func() bool {
		return !comp.Status().Boosted
	})

	recs = sys.records()
	idxOsuSetOther := -1
	idxOsuSetNice := -1
	idxOsuSetAll := -1
	idxOsuRestoreRlimit := -1
	idxCompRestore := -1
	idxXwayRestore := -1
	origRlimit := enforcer.Rlimit{Cur: 200_000, Max: 200_000}
	for i, r := range recs {
		switch {
		case r.Op == "SetScheduler" && r.TID == 500 && r.Policy == procfs.SchedNormal && r.Priority == 0:
			idxOsuSetOther = i
		case r.Op == "SetPriority" && r.TID == 500 && r.Nice == -10:
			idxOsuSetNice = i
		case r.Op == "SetAffinity" && r.TID == 500 && slices.Equal(r.CPUs, topo.All):
			idxOsuSetAll = i
		case r.Op == "SetRTTimeLimit" && r.PID == 500 && r.Limit == origRlimit:
			idxOsuRestoreRlimit = i
		case r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 2:
			idxCompRestore = i
		case r.Op == "SetScheduler" && r.TID == 201 && r.Policy == procfs.SchedNormal:
			idxXwayRestore = i
		}
	}
	if idxOsuSetOther < 0 || idxOsuSetNice < 0 || idxOsuSetAll < 0 || idxOsuRestoreRlimit < 0 || idxCompRestore < 0 || idxXwayRestore < 0 {
		t.Fatalf("missing expected RT exit calls (osuOther=%d osuNice=%d osuAll=%d rlimitRestore=%d comp=%d xway=%d), records=%v",
			idxOsuSetOther, idxOsuSetNice, idxOsuSetAll, idxOsuRestoreRlimit, idxCompRestore, idxXwayRestore, recs)
	}
	if !(idxOsuSetOther < idxOsuSetNice && idxOsuSetNice < idxOsuSetAll && idxOsuSetAll < idxOsuRestoreRlimit) {
		t.Fatalf("INVARIANT VIOLATION: osu! revert must follow sched_setscheduler(OTHER,0) -> setpriority -> setaffinity -> restore RLIMIT_RTTIME: %v", recs)
	}
	if idxOsuRestoreRlimit >= idxCompRestore || idxOsuRestoreRlimit >= idxXwayRestore {
		t.Fatalf("INVARIANT VIOLATION: osu! full revert + RLIMIT_RTTIME restore (%d) MUST complete strictly BEFORE compositor Restore (%d, %d); records=%v",
			idxOsuRestoreRlimit, idxCompRestore, idxXwayRestore, recs)
	}
}

func TestGracefulShutdown_RevertsRTBeforeCompositorRestore(t *testing.T) {
	cfg := loadTestConfig(t)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)
	seedOsu(sys)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	<-disp.Ready()

	st500, _, _ := sys.threadState(500, 500)
	if st500.Scheduler != config.SchedFIFO || !comp.Status().Boosted {
		t.Fatalf("expected active RT + boosted compositor before shutdown, got osu=%+v comp=%+v", st500, comp.Status())
	}

	// Simulate SIGTERM/SIGINT via context cancellation.
	sys.clearLog()
	cancel()
	if err := <-runDone; err != nil {
		t.Fatalf("Run returned error on shutdown: %v", err)
	}

	recs := sys.records()
	idxOsuSetOther := -1
	idxOsuSetNice := -1
	idxOsuSetAll := -1
	idxOsuRestoreRlimit := -1
	idxCompRestore := -1
	idxXwayRestore := -1
	origRlimit := enforcer.Rlimit{Cur: 200_000, Max: 200_000}
	for i, r := range recs {
		switch {
		case r.Op == "SetScheduler" && r.TID == 500 && r.Policy == procfs.SchedNormal && r.Priority == 0:
			idxOsuSetOther = i
		case r.Op == "SetPriority" && r.TID == 500 && r.Nice == 0:
			idxOsuSetNice = i
		case r.Op == "SetAffinity" && r.TID == 500 && slices.Equal(r.CPUs, topo.All):
			idxOsuSetAll = i
		case r.Op == "SetRTTimeLimit" && r.PID == 500 && r.Limit == origRlimit:
			idxOsuRestoreRlimit = i
		case r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 2:
			idxCompRestore = i
		case r.Op == "SetScheduler" && r.TID == 201 && r.Policy == procfs.SchedNormal:
			idxXwayRestore = i
		}
	}

	if idxOsuSetOther < 0 || idxOsuSetNice < 0 || idxOsuSetAll < 0 || idxOsuRestoreRlimit < 0 || idxCompRestore < 0 || idxXwayRestore < 0 {
		t.Fatalf("missing expected shutdown revert records: %v", recs)
	}
	if !(idxOsuSetOther < idxOsuSetNice && idxOsuSetNice < idxOsuSetAll && idxOsuSetAll < idxOsuRestoreRlimit) {
		t.Fatalf("INVARIANT VIOLATION on shutdown: osu! revert + RLIMIT_RTTIME restore order broken: %v", recs)
	}
	if idxOsuRestoreRlimit >= idxCompRestore || idxOsuRestoreRlimit >= idxXwayRestore {
		t.Fatalf("INVARIANT VIOLATION on shutdown: osu! revert + RLIMIT_RTTIME restore (%d) MUST finish strictly BEFORE compositor Restore (%d, %d): %v",
			idxOsuRestoreRlimit, idxCompRestore, idxXwayRestore, recs)
	}
	if comp.Status().Boosted {
		t.Fatalf("compositor must not remain boosted after graceful shutdown")
	}
}

func TestAuxThreadExit_DoesNotKillWorker_MainExitRestoresAll(t *testing.T) {
	cfg := loadTestConfig(t)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)
	seedOsu(sys)
	sys.addProcess(
		config.ProcessIdentity{PID: 600, Comm: "sing-box", Exe: "/usr/bin/sing-box"},
		[]procfs.ThreadStat{
			{PID: 600, TID: 600, Comm: "sing-box", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	<-disp.Ready()

	// Verify VPN yielded to E-cores nice=0 while osu! (tag: game) is active.
	stVPN, cpusVPN, _ := sys.threadState(600, 600)
	if stVPN.Nice != 0 || !slices.Equal(cpusVPN, topo.ECores) {
		t.Fatalf("expected sing-box yielded to e_cores nice=0 while osu! active, got %+v cpus=%v", stVPN, cpusVPN)
	}

	// 1. Auxiliary thread exit (TID 555 != TGID 500): worker MUST stay alive!
	procSrc.ch <- sensors.ProcEvent{
		Kind: sensors.ProcEventExit,
		PID:  500,
		TID:  555,
	}

	// Confirm via Status RPC (acts as a barrier after processing the EXIT event).
	st, err := disp.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.Managed) != 2 || !st.Compositor.Boosted {
		t.Fatalf("auxiliary thread exit MUST NOT kill osu! worker or restore compositor: %+v", st)
	}

	// 2. Verify osu! rolling worker is still alive by cloning a new thread TID 556 and sending FORK.
	sys.addThread(500, procfs.ThreadStat{
		PID: 500, TID: 556, Comm: ".NET Worker", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal,
	})
	procSrc.ch <- sensors.ProcEvent{
		Kind:      sensors.ProcEventFork,
		PID:       500,
		TID:       556,
		ParentPID: 500,
		ParentTID: 500,
	}
	waitUntil(t, 2*time.Second, "living osu! worker promotes forked TID 556", func() bool {
		th, _, ok := sys.threadState(500, 556)
		return ok && th.Scheduler == config.SchedFIFO && th.RTPriority == 1
	})

	// 3. Main thread exit (TID 500 == TGID 500): worker MUST stop, compositor restore, VPN recover!
	sys.removeProcess(500)
	procSrc.ch <- sensors.ProcEvent{
		Kind: sensors.ProcEventExit,
		PID:  500,
		TID:  500,
	}

	waitUntil(t, 2*time.Second, "compositor restored and sing-box recovered after osu! main exit", func() bool {
		if comp.Status().Boosted {
			return false
		}
		th, cpus, ok := sys.threadState(600, 600)
		return ok && th.Nice == -10 && slices.Equal(cpus, topo.All)
	})
}

func TestENOBUFS_ResyncDiscoversMissedProcess(t *testing.T) {
	cfg := loadTestConfig(t)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	<-disp.Ready()

	// Process appears in /proc while its EXEC event was dropped due to Netlink ENOBUFS.
	seedOsu(sys)
	sys.clearLog()
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventResync, Reason: "ENOBUFS"}

	waitUntil(t, 2*time.Second, "ENOBUFS resync discovers osu! and promotes it to FIFO 1", func() bool {
		th, _, ok := sys.threadState(500, 500)
		return ok && th.Scheduler == config.SchedFIFO && th.RTPriority == 1 && comp.Status().Boosted
	})

	// Even during ENOBUFS recovery, compositor EnsureBoost MUST happen strictly before osu! FIFO.
	recs := sys.records()
	idxComp := -1
	idxOsu := -1
	for i, r := range recs {
		if r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 6 {
			idxComp = i
		}
		if r.Op == "SetScheduler" && r.TID == 500 && r.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) {
			idxOsu = i
		}
	}
	if idxComp < 0 || idxOsu < 0 || idxComp >= idxOsu {
		t.Fatalf("ENOBUFS recovery violated boost-before-RT order (comp=%d, osu=%d): %v", idxComp, idxOsu, recs)
	}
}

func loadWarmupTestConfig(t *testing.T, rtDelayMS int) *config.GlobalConfig {
	t.Helper()
	dir := t.TempDir()
	profDir := filepath.Join(dir, "profiles", "defaults")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rootCfg := `{
  profiles_defaults_dir: "./profiles/defaults"
  profiles_user_dir: "./profiles/user"
  enabled_profiles: ["osu", "vpn"]
  compositor: {
    enabled: true
    scheduler: "RR"
    step: 5
    xwayland_step: 3
    max_priority: 45
  }
}`
	osuProf := fmt.Sprintf(`{
  name: "osu"
  priority_order: 10
  tags: ["game", "rt_sensitive"]
  worker_mode: "rolling"
  debounce_ms: 20
  resync_ms: 2000
  rt_delay_ms: %d
  match: { comm_regex: "^osu!$" }
  general: {
    scheduler: "OTHER"
    nice: -20
    affinity: "all"
  }
  power_plans: {
    performance: {
      scheduler: "FIFO"
      priority: 1
      affinity: "p_cores_phys"
      compositor_boost: true
    }
  }
}`, rtDelayMS)
	vpnProf := `{
  name: "vpn"
  priority_order: 20
  tags: ["vpn"]
  worker_mode: "oneshot"
  match: { comm_regex: "^sing-box$" }
  general: { scheduler: "OTHER", nice: -15, affinity: "all" }
  overrides: [
    {
      when: { active_tags_any: ["game"] }
      cap: { scheduler: "OTHER", nice: -10 }
      reason: "cap vpn while game active"
    }
  ]
}`

	cfgPath := filepath.Join(dir, "config.hjson")
	if err := os.WriteFile(cfgPath, []byte(rootCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "osu.hjson"), []byte(osuProf), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "vpn.hjson"), []byte(vpnProf), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestRTWarmup_ExecHoldsInOtherThenPromotesStrictlyInOrder(t *testing.T) {
	cfg := loadWarmupTestConfig(t, 120)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)
	sys.addProcess(
		config.ProcessIdentity{PID: 600, Comm: "sing-box", Exe: "/usr/bin/sing-box"},
		[]procfs.ThreadStat{
			{PID: 600, TID: 600, Comm: "sing-box", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	<-disp.Ready()

	// Fresh osu! EXEC directly in performance mode, with a 200ms rtkit limit and both
	// PipeWire FF 83 and rtkit fallback RR 20 threads present.
	sys.addProcess(
		config.ProcessIdentity{PID: 500, Comm: "osu!", Exe: "/opt/osu/osu!"},
		[]procfs.ThreadStat{
			{PID: 500, TID: 500, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
			{PID: 500, TID: 501, Comm: "data-loop.0", Scheduler: config.SchedFIFO, RTPriority: 83, PolicyRaw: procfs.SchedFIFO},
			{PID: 500, TID: 502, Comm: "rtkit-audio", Scheduler: config.SchedRR, RTPriority: 20, PolicyRaw: procfs.SchedRR},
		},
	)
	sys.setInitialRTTimeLimit(500, enforcer.Rlimit{Cur: 200_000, Max: 200_000})
	sys.clearLog()

	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 500, TID: 500}

	// Wait until the EXEC event is processed by the dispatcher loop.
	var insp InspectResult
	waitUntil(t, 2*time.Second, "osu! registered in rt_warmup after EXEC", func() bool {
		var err error
		insp, err = disp.Inspect(ctx, 500)
		return err == nil && insp.Managed
	})

	// During warm-up:
	// - osu! MUST be held in OTHER nice=-20 + affinity=all (NO SCHED_RESET_ON_FORK, NO FIFO)
	// - compositor MUST NOT be boosted yet
	// - sing-box MUST already receive game-tag cap (-10)
	// - Inspect MUST expose [rt_warmup] trace
	if insp.Contract == nil || !insp.Contract.IsRTWarmup() {
		t.Fatalf("expected managed osu! with [rt_warmup] trace, got %+v", insp)
	}
	if insp.Contract.Scheduler != config.SchedOther || insp.Contract.Nice != -20 || insp.Contract.Affinity != topology.RoleAll {
		t.Fatalf("unexpected warmup contract: %+v", insp.Contract)
	}
	if comp.Status().Boosted {
		t.Fatal("compositor MUST NOT be boosted while osu! is still in rt_warmup")
	}
	stOsu, cpusOsu, _ := sys.threadState(500, 500)
	if stOsu.Scheduler != config.SchedOther || stOsu.Nice != -20 || (stOsu.PolicyRaw&procfs.SchedResetOnFork) != 0 || !slices.Equal(cpusOsu, topo.All) {
		t.Fatalf("osu! during warmup = %+v cpus=%v, want OTHER -20 without SCHED_RESET_ON_FORK on all", stOsu, cpusOsu)
	}
	stVPN, _, _ := sys.threadState(600, 600)
	if stVPN.Nice != -10 {
		t.Fatalf("sing-box during osu! warmup nice=%d, want -10 (game tag active immediately)", stVPN.Nice)
	}

	// After rt_delay_ms expires: automatic transition strictly EnsureBoost -> SetRTTimeLimit -> FIFO 1 + p_cores_phys.
	sys.clearLog()
	waitUntil(t, 2*time.Second, "osu! auto-promotes to FIFO 1 after rt_delay_ms warm-up", func() bool {
		th, cpus, ok := sys.threadState(500, 500)
		return ok && th.Scheduler == config.SchedFIFO && th.RTPriority == 1 && slices.Equal(cpus, topo.PCoresPhys) && comp.Status().Boosted
	})

	// Verify strict ordering: EnsureBoost (kwin TID 101 -> RR 6) < SetRTTimeLimit(500) < SetScheduler(500, FIFO|RESET_ON_FORK, 1).
	recs := sys.records()
	idxComp, idxRlimit, idxOsuRT := -1, -1, -1
	for i, r := range recs {
		if r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 6 && idxComp < 0 {
			idxComp = i
		}
		if r.Op == "SetRTTimeLimit" && r.PID == 500 && r.Limit.Cur == config.DefaultRTTimeLimitUS && idxRlimit < 0 {
			idxRlimit = i
		}
		if r.Op == "SetScheduler" && r.TID == 500 && r.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) && r.Priority == 1 && idxOsuRT < 0 {
			idxOsuRT = i
		}
		if (r.TID == 501 || r.TID == 502) && (r.Op == "SetScheduler" || r.Op == "SetPriority" || r.Op == "SetAffinity") {
			t.Fatalf("protected audio thread TID %d was modified during RT promotion: %v", r.TID, r)
		}
	}
	if idxComp < 0 || idxRlimit < 0 || idxOsuRT < 0 || !(idxComp < idxRlimit && idxRlimit < idxOsuRT) {
		t.Fatalf("post-warmup RT entry violated strict order (comp=%d, rlimit=%d, osuRT=%d): %v", idxComp, idxRlimit, idxOsuRT, recs)
	}

	// Verify native FF 83 and rtkit RR 20 threads remained completely intact.
	stPW, _, _ := sys.threadState(500, 501)
	stRtkit, _, _ := sys.threadState(500, 502)
	if stPW.Scheduler != config.SchedFIFO || stPW.RTPriority != 83 {
		t.Fatalf("PipeWire FF 83 thread altered: %+v", stPW)
	}
	if stRtkit.Scheduler != config.SchedRR || stRtkit.RTPriority != 20 {
		t.Fatalf("rtkit RR 20 thread altered: %+v", stRtkit)
	}

	// Inspect after promotion must no longer show rt_warmup.
	inspAfter, err := disp.Inspect(ctx, 500)
	if err != nil {
		t.Fatalf("Inspect after warmup: %v", err)
	}
	if inspAfter.Contract == nil || inspAfter.Contract.IsRTWarmup() || inspAfter.Contract.Scheduler != config.SchedFIFO {
		t.Fatalf("expected FIFO contract without rt_warmup after promotion, got %+v", inspAfter.Contract)
	}
}

func TestRTWarmup_SwitchToBalancedDuringWarmupStaysNonRT(t *testing.T) {
	cfg := loadWarmupTestConfig(t, 100)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	<-disp.Ready()

	seedOsu(sys)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 500, TID: 500}

	// Wait until EXEC is processed in rt_warmup, then switch to balanced before the 100ms warm-up expires.
	waitUntil(t, 2*time.Second, "osu! enters rt_warmup", func() bool {
		insp, err := disp.Inspect(ctx, 500)
		return err == nil && insp.Managed && insp.Contract != nil && insp.Contract.IsRTWarmup()
	})
	powerSrc.Emit("balanced")

	// Wait past the original 100ms warm-up window.
	time.Sleep(180 * time.Millisecond)

	st, err := disp.Status(ctx)
	if err != nil {
		t.Fatalf("Status after balanced: %v", err)
	}
	if st.PowerProfile != "balanced" || st.Compositor.Boosted {
		t.Fatalf("expected balanced without compositor boost, got %+v", st)
	}
	th, cpus, _ := sys.threadState(500, 500)
	if th.Scheduler != config.SchedOther || th.Nice != -20 || !slices.Equal(cpus, topo.All) {
		t.Fatalf("osu! must stay OTHER -20 on all when switched to balanced during warm-up, got %+v cpus=%v", th, cpus)
	}
}

func TestRTWarmup_ColdStartSkipsDelayForAlreadyRunningOldProcess(t *testing.T) {
	// Configure a long 60s rt_delay_ms so if warm-up were NOT skipped, the test would fail immediately.
	cfg := loadWarmupTestConfig(t, 60_000)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)
	seedOsu(sys)
	// osu! has already been running for 120s (> 60s rt_delay_ms).
	sys.setProcessAge(500, 120*time.Second)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	<-disp.Ready()

	// Must already be promoted to FIFO 1 + p_cores_phys right after Ready() with zero delay!
	th, cpus, ok := sys.threadState(500, 500)
	if !ok || th.Scheduler != config.SchedFIFO || th.RTPriority != 1 || !slices.Equal(cpus, topo.PCoresPhys) {
		t.Fatalf("old process on cold-start should skip rt_delay_ms immediately, got %+v cpus=%v", th, cpus)
	}
	if !comp.Status().Boosted {
		t.Fatal("compositor should be boosted immediately for already-old RT process on cold start")
	}
}

func TestModel2A_PerThreadRT_Warmup_LiveHotSwap_And_Shutdown(t *testing.T) {
	dir := t.TempDir()
	profDir := filepath.Join(dir, "profiles", "defaults")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rootCfg := `{
  profiles_defaults_dir: "./profiles/defaults"
  profiles_user_dir: "./profiles/user"
  enabled_profiles: ["osu"]
  compositor: {
    enabled: true
    scheduler: "RR"
    step: 2
    xwayland_step: 1
    max_priority: 45
  }
}`
	osuProf := `{
  name: "osu"
  tags: ["game"]
  worker_mode: "rolling"
  debounce_ms: 20
  resync_ms: 5000
  rt_delay_ms: 120
  match: { comm_regex: "^osu!$" }
  general: { scheduler: "OTHER", nice: -5, affinity: "all" }
  power_plans: { power-saver: { nice: 0 } }
  thread_rules: [
    {
      name: "critical"
      label: "Critical gameplay & input"
      match_any: [
        { main_thread: true }
        { comm_regex: "^(Draw \\(GameThrea|HID System Even)$" }
      ]
      general: { scheduler: "OTHER", nice: -20, affinity: "all" }
      power_plans: {
        power-saver: { nice: -5 }
        performance: { scheduler: "FIFO", priority: 1, affinity: "p_cores_phys", compositor_boost: true }
      }
    }
    {
      name: "gc"
      label: "GC & Finalizer"
      match: { comm_regex: "^(\\.NET BGC|\\.NET Finalizer)$" }
      general: { scheduler: "OTHER", nice: -15, affinity: "all" }
      power_plans: { power-saver: { nice: -5 } }
    }
  ]
  protected_threads: [
    { name: "rt_audio_fifo", match: { scheduler: "FIFO", min_priority: 50 }, action: "protect" }
    { name: "rt_audio_rr",   match: { scheduler: "RR",   min_priority: 2  }, action: "protect" }
    { name: "batch_workers", match: { scheduler: "BATCH"                  }, action: "protect" }
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "config.hjson"), []byte(rootCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profDir, "osu.hjson"), []byte(osuProf), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)
	seedWaylandCompositor(sys)

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New dispatcher: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- disp.Run(ctx) }()
	<-disp.Ready()

	// Spawn osu! via fresh EXEC in performance mode with mixed critical/gc/shader/bg/protected threads.
	sys.addProcess(
		config.ProcessIdentity{PID: 500, Comm: "osu!", Exe: "/opt/osu/osu!"},
		[]procfs.ThreadStat{
			{PID: 500, TID: 500, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},               // main -> critical
			{PID: 500, TID: 501, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},               // aux -> default bg
			{PID: 500, TID: 502, Comm: "Draw (GameThrea", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},    // critical
			{PID: 500, TID: 503, Comm: ".NET BGC", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},           // gc
			{PID: 500, TID: 504, Comm: "osu!:sh0", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},           // shader -> default bg
			{PID: 500, TID: 505, Comm: "data-loop.0", Scheduler: config.SchedFIFO, RTPriority: 83, PolicyRaw: procfs.SchedFIFO},    // protected
		},
	)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 500, TID: 500}

	// 1. During 120ms warm-up: critical MUST stay OTHER -20 (no RT, no SCHED_RESET_ON_FORK), compositor NOT boosted!
	waitUntil(t, 500*time.Millisecond, "osu! enters rt_warmup in OTHER", func() bool {
		st, err := disp.Status(ctx)
		return err == nil && len(st.Managed) == 1 && st.Managed[0].Contract.IsRTWarmup()
	})
	thMain, _, _ := sys.threadState(500, 500)
	thDraw, _, _ := sys.threadState(500, 502)
	if thMain.Scheduler != config.SchedOther || thMain.Nice != -20 || thDraw.Scheduler != config.SchedOther || thDraw.Nice != -20 {
		t.Fatalf("during rt_warmup critical threads must be OTHER -20, got main=%+v draw=%+v", thMain, thDraw)
	}
	if comp.Status().Boosted {
		t.Fatal("compositor must NOT be boosted during rt_warmup")
	}

	// 2. After warm-up finishes: compositor EnsureBoost MUST run strictly BEFORE critical enters FIFO 1!
	sys.clearLog()
	waitUntil(t, 2*time.Second, "critical threads promoted to FIFO 1 after warm-up", func() bool {
		th, cpus, ok := sys.threadState(500, 502)
		return ok && th.Scheduler == config.SchedFIFO && th.RTPriority == 1 && slices.Equal(cpus, topo.PCoresPhys)
	})
	if !comp.Status().Boosted || comp.Status().CompositorPrio != 3 || comp.Status().XWaylandPrio != 2 {
		t.Fatalf("expected compositor boosted (+2/+1 -> RR 3 / RR 2), got %+v", comp.Status())
	}
	recs := sys.records()
	idxCompBoost := -1
	idxCritRT := -1
	for i, r := range recs {
		if r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 3 && idxCompBoost < 0 {
			idxCompBoost = i
		}
		if r.Op == "SetScheduler" && (r.TID == 500 || r.TID == 502) && r.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) && idxCritRT < 0 {
			idxCritRT = i
		}
	}
	if idxCompBoost < 0 || idxCritRT < 0 || idxCompBoost >= idxCritRT {
		t.Fatalf("compositor EnsureBoost (%d) must precede thread_rules RT entry (%d)", idxCompBoost, idxCritRT)
	}

	// Verify GC stayed OTHER -15 all, osu!:sh0 & aux osu! stayed OTHER -5 all, PipeWire stayed FF 83.
	thGC, cpusGC, _ := sys.threadState(500, 503)
	thShader, cpusShader, _ := sys.threadState(500, 504)
	thAux, cpusAux, _ := sys.threadState(500, 501)
	thPW, _, _ := sys.threadState(500, 505)
	if thGC.Scheduler != config.SchedOther || thGC.Nice != -15 || !slices.Equal(cpusGC, topo.All) {
		t.Fatalf("GC thread = %+v cpus=%v, want OTHER -15 all", thGC, cpusGC)
	}
	if thShader.Scheduler != config.SchedOther || thShader.Nice != -5 || !slices.Equal(cpusShader, topo.All) {
		t.Fatalf("osu!:sh0 = %+v cpus=%v, want OTHER -5 all", thShader, cpusShader)
	}
	if thAux.Scheduler != config.SchedOther || thAux.Nice != -5 || !slices.Equal(cpusAux, topo.All) {
		t.Fatalf("aux osu! (TID!=PID) = %+v cpus=%v, want OTHER -5 all", thAux, cpusAux)
	}
	if thPW.Scheduler != config.SchedFIFO || thPW.RTPriority != 83 {
		t.Fatalf("protected PipeWire = %+v, want untouched FF 83", thPW)
	}

	// Verify InspectWithThreads returns all 6 threads with accurate groups.
	insp, err := disp.InspectWithThreads(ctx, 500, true)
	if err != nil || len(insp.Threads) != 6 {
		t.Fatalf("InspectWithThreads(500, true): err=%v len=%d", err, len(insp.Threads))
	}

	// 3. Live Hot-Swap performance -> balanced: critical reverts to OTHER -20 strictly BEFORE compositor Restore!
	sys.clearLog()
	powerSrc.Emit("balanced")
	waitUntil(t, 2*time.Second, "balanced hot-swap reverts critical and restores compositor", func() bool {
		th, cpus, _ := sys.threadState(500, 502)
		return !comp.Status().Boosted && th.Scheduler == config.SchedOther && th.Nice == -20 && slices.Equal(cpus, topo.All)
	})
	recs = sys.records()
	idxLastCritRevert := -1
	idxCompRestore := -1
	for i, r := range recs {
		if r.Op == "SetScheduler" && (r.TID == 500 || r.TID == 502) && r.Policy == procfs.SchedNormal {
			idxLastCritRevert = i
		}
		if r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 2 && idxCompRestore < 0 {
			idxCompRestore = i
		}
	}
	if idxLastCritRevert < 0 || idxCompRestore < 0 || idxLastCritRevert >= idxCompRestore {
		t.Fatalf("critical RT revert (%d) must precede compositor Restore (%d)", idxLastCritRevert, idxCompRestore)
	}

	// 4. Switch back to performance, then verify gracefulShutdown reverts critical BEFORE compositor Restore!
	powerSrc.Emit("performance")
	waitUntil(t, 2*time.Second, "re-enter performance RT", func() bool {
		th, _, _ := sys.threadState(500, 502)
		return th.Scheduler == config.SchedFIFO && comp.Status().Boosted
	})
	sys.clearLog()
	cancel()
	<-runDone

	thDrawAfter, cpusAfter, _ := sys.threadState(500, 502)
	if thDrawAfter.Scheduler != config.SchedOther || !slices.Equal(cpusAfter, topo.All) || comp.Status().Boosted {
		t.Fatalf("gracefulShutdown must revert thread_rules RT & compositor, got draw=%+v cpus=%v comp=%+v", thDrawAfter, cpusAfter, comp.Status())
	}
	recs = sys.records()
	idxLastCritRevert = -1
	idxCompRestore = -1
	for i, r := range recs {
		if r.Op == "SetScheduler" && (r.TID == 500 || r.TID == 502) && r.Policy == procfs.SchedNormal {
			idxLastCritRevert = i
		}
		if r.Op == "SetScheduler" && r.TID == 101 && r.Priority == 2 && idxCompRestore < 0 {
			idxCompRestore = i
		}
	}
	if idxLastCritRevert < 0 || idxCompRestore < 0 || idxLastCritRevert >= idxCompRestore {
		t.Fatalf("shutdown critical revert (%d) must precede compositor Restore (%d)", idxLastCritRevert, idxCompRestore)
	}
}

func TestGamemodeDetectionInStatusInspectDryRunAndLateExec(t *testing.T) {
	cfg := loadTestConfig(t)
	topo := testHybridTopology()
	sys := newFakeSystem(topo.All)

	// Managed game running at cold start under gamemoderun.
	sys.addProcess(
		config.ProcessIdentity{PID: 600, Comm: "osu!", Exe: "/opt/osu/osu!"},
		[]procfs.ThreadStat{{PID: 600, TID: 600, Comm: "osu!", Scheduler: config.SchedOther}},
	)
	sys.setGamemode(600, procfs.GamemodeDetection{
		Detected: true,
		Source:   "maps: libgamemodeauto.so.0.0.0",
	})

	// Unmatched process also wrapped in gamemoderun (verifies Inspect works for unmanaged PIDs too).
	sys.addProcess(
		config.ProcessIdentity{PID: 700, Comm: "random_game", Exe: "/games/random_game"},
		[]procfs.ThreadStat{{PID: 700, TID: 700, Comm: "random_game", Scheduler: config.SchedOther}},
	)
	sys.setGamemode(700, procfs.GamemodeDetection{
		Detected: true,
		Source:   "LD_PRELOAD: libgamemodeauto.so.0",
	})

	// 1. DryRun attaches structured gamemoded warning to matched process.
	dry, err := DryRun(cfg, sys, "performance", 99999)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if len(dry.Entries) != 1 || len(dry.Entries[0].Warnings) != 1 {
		t.Fatalf("expected 1 dry-run entry with 1 warning, got %+v", dry.Entries)
	}
	if dry.Entries[0].Warnings[0].Code != config.WarnGamemodeDetected {
		t.Fatalf("unexpected dry-run warning: %+v", dry.Entries[0].Warnings[0])
	}

	// 2. Live dispatcher: captures logs to assert single WARN per PID without spam.
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	enf := enforcer.New(sys, sys)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("balanced")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		Logger:      logger,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("dispatcher.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = disp.Run(ctx)
	}()
	stopped := false
	stopDisp := func() {
		if !stopped {
			stopped = true
			cancel()
			<-runDone
		}
	}
	defer stopDisp()
	<-disp.Ready()

	// Repeated Status calls should report the warning AND log it only once for PID 600.
	st1, err := disp.Status(ctx)
	if err != nil {
		t.Fatalf("Status(1): %v", err)
	}
	if len(st1.Managed) != 1 || len(st1.Managed[0].Warnings) != 1 || st1.Managed[0].Warnings[0].Code != config.WarnGamemodeDetected {
		t.Fatalf("expected gamemoded warning on PID 600 in Status, got %+v", st1.Managed)
	}
	_, _ = disp.Status(ctx)

	// Inspect both managed PID 600 and unmanaged PID 700.
	insp600, err := disp.Inspect(ctx, 600)
	if err != nil || len(insp600.Warnings) != 1 || insp600.Warnings[0].Code != config.WarnGamemodeDetected {
		t.Fatalf("Inspect(600): err=%v warnings=%+v", err, insp600.Warnings)
	}
	insp700, err := disp.Inspect(ctx, 700)
	if err != nil || insp700.Matched || len(insp700.Warnings) != 1 || insp700.Warnings[0].Code != config.WarnGamemodeDetected {
		t.Fatalf("Inspect(700): err=%v matched=%v warnings=%+v", err, insp700.Matched, insp700.Warnings)
	}

	// 3. Simulate EXEC where libgamemodeauto.so is mapped slightly AFTER execve (caught on first FORK).
	sys.addProcess(
		config.ProcessIdentity{PID: 601, Comm: "osu!", Exe: "/opt/osu/osu!"},
		[]procfs.ThreadStat{{PID: 601, TID: 601, Comm: "osu!", Scheduler: config.SchedOther}},
	)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 601, TID: 601}
	waitUntil(t, 2*time.Second, "PID 601 managed", func() bool {
		st, err := disp.Status(ctx)
		return err == nil && len(st.Managed) == 2
	})

	// Now ld-linux finishes mapping libgamemodeauto.so and the game forks its first thread.
	sys.setGamemode(601, procfs.GamemodeDetection{
		Detected: true,
		Source:   "maps: libgamemodeauto.so.0.0.0",
	})
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventFork, PID: 601, TID: 602, ParentPID: 601}

	waitUntil(t, 2*time.Second, "PID 601 late gamemoded warning detected", func() bool {
		st, err := disp.Status(ctx)
		if err != nil {
			return false
		}
		for _, m := range st.Managed {
			if m.PID == 601 && len(m.Warnings) == 1 && m.Warnings[0].Code == config.WarnGamemodeDetected {
				return true
			}
		}
		return false
	})

	// Stop dispatcher before reading logBuf so -race sees a clean happens-before boundary.
	stopDisp()

	// Ensure log deduplication: exactly 2 warn lines (one for PID 600, one for PID 601).
	warnCount := strings.Count(logBuf.String(), "code=gamemoded_detected")
	if warnCount != 2 {
		t.Fatalf("expected exactly 2 deduplicated gamemoded_detected log warnings, got %d:\n%s", warnCount, logBuf.String())
	}
}

func TestDispatcher_PauseResume_RevertOrder_ProtectedAndEvents(t *testing.T) {
	allCPUs := []int{0, 1, 2, 3, 4, 5, 6, 7}
	topo := &topology.Topology{
		All:        allCPUs,
		PCoresAll:  []int{0, 1, 2, 3},
		PCoresPhys: []int{0, 2},
		ECores:     []int{4, 5, 6, 7},
		Hybrid:     true,
	}

	sys := newFakeSystem(allCPUs)
	// Compositor: kwin_wayland with native RR 1 thread (TID 100).
	sys.addProcess(
		config.ProcessIdentity{PID: 100, Comm: "kwin_wayland"},
		[]procfs.ThreadStat{
			{PID: 100, TID: 100, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 1, PolicyRaw: procfs.SchedRR},
		},
	)
	// RT workload: osu! (PID 200) with main thread (200), protected PipeWire FF 83 thread (201), and original 200ms RLIMIT_RTTIME.
	sys.addProcess(
		config.ProcessIdentity{PID: 200, Comm: "osu!"},
		[]procfs.ThreadStat{
			{PID: 200, TID: 200, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0},
			{PID: 200, TID: 201, Comm: "data-loop.0", Scheduler: config.SchedFIFO, RTPriority: 83, PolicyRaw: procfs.SchedFIFO},
		},
	)
	sys.rlimits[200] = enforcer.Rlimit{Cur: 200_000, Max: 200_000}

	// Non-RT nice workload: sing-box (PID 300) running at OTHER nice -15.
	sys.addProcess(
		config.ProcessIdentity{PID: 300, Comm: "sing-box"},
		[]procfs.ThreadStat{
			{PID: 300, TID: 300, Comm: "sing-box", Scheduler: config.SchedOther, Nice: 0},
		},
	)

	cfgDir := t.TempDir()
	defDir := filepath.Join(cfgDir, "profiles", "defaults")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeH := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeH(filepath.Join(cfgDir, "config.hjson"), `{
		enabled_profiles: ["osu", "vpn"]
		rt_time_limit: "10s"
		compositor: { enabled: true, scheduler: "RR", step: 2, xwayland_step: 1, max_priority: 45 }
	}`)
	writeH(filepath.Join(defDir, "osu.hjson"), `{
		name: "osu"
		meta: {
			summary: "osu low-latency RT profile"
			risk: "medium"
		}
		match: { comm_regex: "^osu!$" }
		general: { scheduler: "OTHER", nice: -20, affinity: "all" }
		power_plans: {
			performance: { scheduler: "FIFO", priority: 2, affinity: "p_cores_phys", compositor_boost: true }
		}
	}`)
	writeH(filepath.Join(defDir, "vpn.hjson"), `{
		name: "vpn"
		match: { comm_regex: "^sing-box$" }
		general: { scheduler: "OTHER", nice: -15, affinity: "all" }
	}`)

	cfg, err := config.Load(filepath.Join(cfgDir, "config.hjson"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	enf := enforcer.New(sys, sys)
	enf.SetSelfPID(99999)
	enf.SetRTTimeLimitUS(cfg.RTTimeLimitUS())
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := &fakeProcSource{ch: make(chan sensors.ProcEvent, 32)}
	powerSrc := &fakePowerSource{current: "performance", ch: make(chan string, 8)}

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("dispatcher.New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = disp.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()
	<-disp.Ready()

	// Verify active initial enforcement.
	st, err := disp.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Paused || len(st.Managed) != 2 || !st.Compositor.Boosted || st.Compositor.CompositorPrio != 4 {
		t.Fatalf("unexpected initial status: %+v", st)
	}
	// Verify Inspect includes ProfileMeta.
	insp, err := disp.Inspect(ctx, 200)
	if err != nil || insp.ProfileMeta == nil || insp.ProfileMeta.Risk != config.RiskMedium {
		t.Fatalf("Inspect(200) missing expected ProfileMeta: err=%v meta=%+v", err, insp.ProfileMeta)
	}

	// Clear syscall log before Pause to assert strict RT-exit ordering!
	sys.clearLog()

	pRes, err := disp.Pause(ctx)
	if err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if !pRes.Paused || pRes.AlreadyInState || pRes.RevertedProcesses != 2 || pRes.CompositorBoosted {
		t.Fatalf("unexpected Pause result: %+v", pRes)
	}

	// Verify strict Pause revert ordering:
	// osu! TID 200 reverted to SCHED_OTHER (no RESET_ON_FORK) -> SetPriority(0) -> SetAffinity(all)
	// -> RLIMIT_RTTIME restored to 200_000 -> compositor TID 100 restored to RR 1.
	recs := sys.records()
	idxTargetSched := -1
	idxTargetNice := -1
	idxRTTimerRestore := -1
	idxCompRestore := -1
	idxVPNNice := -1
	for i, r := range recs {
		if r.Op == "SetScheduler" && r.TID == 201 {
			t.Fatalf("Pause must NOT touch protected PipeWire thread TID 201: %+v", recs)
		}
		if r.Op == "SetScheduler" && r.TID == 200 && r.Policy == procfs.SchedNormal && r.Priority == 0 {
			idxTargetSched = i
		}
		if r.Op == "SetPriority" && r.TID == 200 && r.Nice == 0 {
			idxTargetNice = i
		}
		if r.Op == "SetRTTimeLimit" && r.PID == 200 && r.Limit.Cur == 200_000 {
			idxRTTimerRestore = i
		}
		if r.Op == "SetScheduler" && r.TID == 100 && r.Policy == (procfs.SchedRR|procfs.SchedResetOnFork) && r.Priority == 1 {
			idxCompRestore = i
		}
		if r.Op == "SetPriority" && r.TID == 300 && r.Nice == 0 {
			idxVPNNice = i
		}
	}
	if idxTargetSched < 0 || idxTargetNice < 0 || idxRTTimerRestore < 0 || idxCompRestore < 0 || idxVPNNice < 0 {
		t.Fatalf("missing expected revert syscalls on Pause (sched=%d nice=%d rlimit=%d comp=%d vpn=%d):\n%v",
			idxTargetSched, idxTargetNice, idxRTTimerRestore, idxCompRestore, idxVPNNice, recs)
	}
	if !(idxTargetSched < idxTargetNice && idxTargetNice < idxRTTimerRestore && idxRTTimerRestore < idxCompRestore) {
		t.Fatalf("Pause violated strict RT-exit order (sched=%d < nice=%d < rlimit=%d < comp=%d):\n%v",
			idxTargetSched, idxTargetNice, idxRTTimerRestore, idxCompRestore, recs)
	}

	// Verify final OS state while paused: osu! OTHER 0 all, protected 201 still FIFO 83, vpn OTHER 0, kwin RR 1.
	st200, cpus200, _ := sys.threadState(200, 200)
	st201, _, _ := sys.threadState(200, 201)
	st300, _, _ := sys.threadState(300, 300)
	st100, _, _ := sys.threadState(100, 100)
	if st200.Scheduler != config.SchedOther || st200.Nice != 0 || !slices.Equal(cpus200, allCPUs) {
		t.Fatalf("osu! main thread not reverted: %+v cpus=%v", st200, cpus200)
	}
	if st201.Scheduler != config.SchedFIFO || st201.RTPriority != 83 {
		t.Fatalf("protected PipeWire thread altered on Pause: %+v", st201)
	}
	if st300.Scheduler != config.SchedOther || st300.Nice != 0 {
		t.Fatalf("sing-box not reverted to nice 0 on Pause: %+v", st300)
	}
	if st100.Scheduler != config.SchedRR || st100.RTPriority != 1 {
		t.Fatalf("kwin_wayland not restored on Pause: %+v", st100)
	}

	// Idempotent second Pause.
	pRes2, err := disp.Pause(ctx)
	if err != nil || !pRes2.Paused || !pRes2.AlreadyInState {
		t.Fatalf("second Pause = (%+v, %v), want AlreadyInState=true", pRes2, err)
	}

	// Status while paused reports Paused=true and zero managed workers.
	stPaused, err := disp.Status(ctx)
	if err != nil || !stPaused.Paused || stPaused.PausedSince == nil || len(stPaused.Managed) != 0 {
		t.Fatalf("unexpected paused Status: %+v err=%v", stPaused, err)
	}

	// While paused, EXEC events and Reload must NOT touch any processes.
	sys.clearLog()
	sys.addProcess(
		config.ProcessIdentity{PID: 400, Comm: "sing-box"},
		[]procfs.ThreadStat{{PID: 400, TID: 400, Comm: "sing-box", Scheduler: config.SchedOther, Nice: 0}},
	)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 400, TID: 400}
	if err := disp.Reload(ctx, cfg); err != nil {
		t.Fatalf("Reload while paused: %v", err)
	}
	if len(sys.records()) != 0 {
		t.Fatalf("expected zero syscalls while paused, got %v", sys.records())
	}

	// Resume must boost compositor BEFORE promoting osu! back to RT, and pick up PID 400 too.
	sys.clearLog()
	rRes, err := disp.Resume(ctx)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if rRes.Paused || rRes.AlreadyInState || rRes.ManagedProcesses != 3 || !rRes.CompositorBoosted {
		t.Fatalf("unexpected Resume result: %+v", rRes)
	}

	resumeRecs := sys.records()
	idxCompBoost := -1
	idxRlimitRaise := -1
	idxOsuRT := -1
	for i, r := range resumeRecs {
		if r.Op == "SetScheduler" && r.TID == 100 && r.Policy == (procfs.SchedRR|procfs.SchedResetOnFork) && r.Priority == 4 {
			idxCompBoost = i
		}
		if r.Op == "SetRTTimeLimit" && r.PID == 200 && r.Limit.Cur == 10_000_000 {
			idxRlimitRaise = i
		}
		if r.Op == "SetScheduler" && r.TID == 200 && r.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) && r.Priority == 2 {
			idxOsuRT = i
		}
	}
	if !(idxCompBoost >= 0 && idxCompBoost < idxRlimitRaise && idxRlimitRaise < idxOsuRT) {
		t.Fatalf("Resume violated strict RT-entry order (comp=%d < rlimit=%d < rt=%d):\n%v",
			idxCompBoost, idxRlimitRaise, idxOsuRT, resumeRecs)
	}

	// Idempotent second Resume.
	rRes2, err := disp.Resume(ctx)
	if err != nil || rRes2.Paused || !rRes2.AlreadyInState {
		t.Fatalf("second Resume = (%+v, %v), want AlreadyInState=true", rRes2, err)
	}
}

func writeHJSON(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

type fakeSystemWithXWayland struct {
	*fakeSystem
	xwayMu      sync.Mutex
	xwayClients map[int]bool
	xwayErr     error
}

func newFakeSystemWithXWayland(allCPUs []int) *fakeSystemWithXWayland {
	return &fakeSystemWithXWayland{
		fakeSystem:  newFakeSystem(allCPUs),
		xwayClients: make(map[int]bool),
	}
}

func (f *fakeSystemWithXWayland) setXWaylandClient(pid int, isXWay bool) {
	f.xwayMu.Lock()
	defer f.xwayMu.Unlock()
	if isXWay {
		f.xwayClients[pid] = true
	} else {
		delete(f.xwayClients, pid)
	}
}

func (f *fakeSystemWithXWayland) IsXWaylandClient(targetPID int, xwaylandPIDs []int) (bool, error) {
	f.xwayMu.Lock()
	defer f.xwayMu.Unlock()
	if f.xwayErr != nil {
		return false, f.xwayErr
	}
	if len(xwaylandPIDs) == 0 {
		return false, nil
	}
	return f.xwayClients[targetPID], nil
}

func TestSmartCompositor_NativeWaylandSkipsXWayland_AndSunshineLadder(t *testing.T) {
	topo := testHybridTopology()
	sys := newFakeSystemWithXWayland(topo.All)
	// kwin_wayland (PID 100, native RR 1) + Xwayland (PID 200, OTHER 0)
	sys.addProcess(
		config.ProcessIdentity{PID: 100, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland"},
		[]procfs.ThreadStat{
			{PID: 100, TID: 101, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 1, PolicyRaw: procfs.SchedRR},
			{PID: 100, TID: 102, Comm: "kwin_dbus", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)
	sys.addProcess(
		config.ProcessIdentity{PID: 200, Comm: "Xwayland", Exe: "/usr/bin/Xwayland"},
		[]procfs.ThreadStat{
			{PID: 200, TID: 201, Comm: "Xwayland", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
			{PID: 200, TID: 202, Comm: "Xwayland:sh0", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)

	// Native Wayland osu! (PID 500) + Sunshine (PID 600); neither is an XWayland client.
	sys.addProcess(
		config.ProcessIdentity{PID: 500, Comm: "osu!", Exe: "/opt/osu/osu!"},
		[]procfs.ThreadStat{
			{PID: 500, TID: 500, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)
	sys.addProcess(
		config.ProcessIdentity{PID: 600, Comm: "sunshine", Exe: "/usr/bin/sunshine"},
		[]procfs.ThreadStat{
			{PID: 600, TID: 600, Comm: "sunshine", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)

	dir := t.TempDir()
	writeHJSON(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["osu", "sunshine", "csgo"]
	  compositor: { enabled: true, scheduler: "RR", step: 2, xwayland_step: 1, max_priority: 45 }
	}`)
	writeHJSON(t, filepath.Join(dir, "profiles", "defaults", "osu.hjson"), `{
	  name: "osu"
	  wayland: "auto"
	  worker_mode: "oneshot"
	  match: { comm_regex: "^osu!$" }
	  general: { scheduler: "FIFO", priority: 2, affinity: "p_cores_phys", compositor_boost: true }
	}`)
	writeHJSON(t, filepath.Join(dir, "profiles", "defaults", "sunshine.hjson"), `{
	  name: "sunshine"
	  wayland: "auto"
	  worker_mode: "oneshot"
	  match: { comm_regex: "^sunshine$" }
	  general: { scheduler: "FIFO", priority: 3, affinity: "all", compositor_boost: true }
	}`)
	writeHJSON(t, filepath.Join(dir, "profiles", "defaults", "csgo.hjson"), `{
	  name: "csgo"
	  wayland: "auto"
	  worker_mode: "oneshot"
	  match: { comm_regex: "^csgo_linux64$" }
	  general: { scheduler: "FIFO", priority: 1, affinity: "p_cores_phys", compositor_boost: true }
	}`)

	cfg, err := config.Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	enf := enforcer.New(sys, sys)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("performance")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		Logger:      slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-disp.Ready()

	// Phase 1: Only native Wayland osu! (FF 2) + Sunshine (FF 3) active:
	// kwin_wayland MUST be RR 5, Xwayland MUST stay untouched (OTHER 0)!
	st := comp.Status()
	if !st.Boosted || st.XWaylandBoosted || st.CompositorPrio != 5 || st.XWaylandPrio != 0 {
		t.Fatalf("expected Wayland-only boost RR 5 (Xwayland idle), got %+v", st)
	}
	thXWay, _, _ := sys.threadState(200, 201)
	if thXWay.Scheduler != config.SchedOther {
		t.Fatalf("Xwayland must NOT be boosted when only native Wayland clients run, got %+v", thXWay)
	}

	// Verify status exposes display_protocol == "wayland" on managed workers.
	ds, err := disp.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, m := range ds.Managed {
		if m.DisplayProtocol != config.DisplayWayland {
			t.Fatalf("PID %d display_protocol = %q, want wayland", m.PID, m.DisplayProtocol)
		}
	}

	// Phase 2: XWayland csgo_linux64 (PID 700, FF 1) launches -> Xwayland climbs to RR 4 (below kwin RR 5, above Sunshine FF 3)!
	sys.setXWaylandClient(700, true)
	sys.addProcess(
		config.ProcessIdentity{PID: 700, Comm: "csgo_linux64", Exe: "/games/csgo_linux64"},
		[]procfs.ThreadStat{
			{PID: 700, TID: 700, Comm: "csgo_linux64", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 700, TID: 700}

	waitUntil(t, 2*time.Second, "Xwayland boosted to RR 4 when csgo joins Sunshine+osu!", func() bool {
		cs := comp.Status()
		return cs.Boosted && cs.XWaylandBoosted && cs.CompositorPrio == 5 && cs.XWaylandPrio == 4
	})
	thXWay, _, _ = sys.threadState(200, 201)
	thXWaySh, _, _ := sys.threadState(200, 202)
	if thXWay.Scheduler != config.SchedRR || thXWay.RTPriority != 4 {
		t.Fatalf("Xwayland main = %+v, want RR 4", thXWay)
	}
	if thXWaySh.Scheduler != config.SchedOther {
		t.Fatalf("Xwayland:sh0 must stay OTHER, got %+v", thXWaySh)
	}

	// Phase 3: csgo exits while Sunshine (FF 3) + osu! (FF 2) stay running ->
	// Xwayland MUST be restored immediately to OTHER 0 while kwin_wayland stays RR 5!
	sys.removeProcess(700)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExit, PID: 700, TID: 700}

	waitUntil(t, 2*time.Second, "Xwayland partially restored after csgo exits", func() bool {
		cs := comp.Status()
		return cs.Boosted && !cs.XWaylandBoosted && cs.CompositorPrio == 5 && cs.XWaylandPrio == 0
	})
	thXWay, _, _ = sys.threadState(200, 201)
	thKWin, _, _ := sys.threadState(100, 101)
	if thXWay.Scheduler != config.SchedOther || thXWay.Nice != 0 {
		t.Fatalf("Xwayland must be restored to OTHER 0 after csgo exits, got %+v", thXWay)
	}
	if thKWin.Scheduler != config.SchedRR || thKWin.RTPriority != 5 {
		t.Fatalf("kwin_wayland must remain RR 5 for Sunshine+osu!, got %+v", thKWin)
	}
}

func TestSmartCompositor_SchedOtherGameBoostAndLazyForkDetection(t *testing.T) {
	topo := testHybridTopology()
	sys := newFakeSystemWithXWayland(topo.All)
	sys.addProcess(
		config.ProcessIdentity{PID: 100, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland"},
		[]procfs.ThreadStat{
			{PID: 100, TID: 101, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 1, PolicyRaw: procfs.SchedRR},
		},
	)
	sys.addProcess(
		config.ProcessIdentity{PID: 200, Comm: "Xwayland", Exe: "/usr/bin/Xwayland"},
		[]procfs.ThreadStat{
			{PID: 200, TID: 201, Comm: "Xwayland", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)

	dir := t.TempDir()
	writeHJSON(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["csgo"]
	  compositor: { enabled: true, scheduler: "RR", step: 2, xwayland_step: 1, max_priority: 45 }
	}`)
	writeHJSON(t, filepath.Join(dir, "profiles", "defaults", "csgo.hjson"), `{
	  name: "csgo"
	  wayland: "auto"
	  worker_mode: "rolling"
	  debounce_ms: 10
	  resync_ms: 5000
	  match: { comm_regex: "^csgo_linux64$" }
	  general: { scheduler: "OTHER", nice: -15, affinity: "all", compositor_boost: true }
	  power_plans: {
	    power-saver: { nice: -5, compositor_boost: false }
	  }
	}`)

	cfg, err := config.Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	enf := enforcer.New(sys, sys)
	comp := compositor.NewManager(cfg.Compositor, sys, enf)
	procSrc := newFakeProcSource()
	powerSrc := newFakePowerSource("balanced")

	disp, err := New(Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        sys,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  procSrc,
		PowerSource: powerSrc,
		Logger:      slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
		SelfPID:     99999,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- disp.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	<-disp.Ready()

	// Step 1: csgo starts in balanced (SCHED_OTHER -15, compositor_boost: true),
	// before opening its X11 socket (detector returns false on initial EXEC).
	sys.addProcess(
		config.ProcessIdentity{PID: 700, Comm: "csgo_linux64"},
		[]procfs.ThreadStat{
			{PID: 700, TID: 700, Comm: "csgo_linux64", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal},
		},
	)
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventExec, PID: 700, TID: 700}

	waitUntil(t, 2*time.Second, "non-RT boost lifts kwin_wayland to RR 2 (Xwayland still idle)", func() bool {
		cs := comp.Status()
		return cs.Boosted && !cs.XWaylandBoosted && cs.CurrentMaxRT == 0 && cs.CompositorPrio == 2
	})

	// Step 2: csgo opens X11 socket and spawns SDL thread -> ProcEventFork re-probes and boosts Xwayland to RR 1!
	sys.setXWaylandClient(700, true)
	sys.addThread(700, procfs.ThreadStat{PID: 700, TID: 701, Comm: "MatQueue", Scheduler: config.SchedOther, Nice: 0, PolicyRaw: procfs.SchedNormal})
	procSrc.ch <- sensors.ProcEvent{Kind: sensors.ProcEventFork, PID: 700, TID: 701, ParentPID: 700}

	waitUntil(t, 2*time.Second, "lazy FORK probe detects XWayland and boosts Xwayland to RR 1", func() bool {
		cs := comp.Status()
		return cs.Boosted && cs.XWaylandBoosted && cs.CompositorPrio == 2 && cs.XWaylandPrio == 1
	})
	thKWin, _, _ := sys.threadState(100, 101)
	thXWay, _, _ := sys.threadState(200, 201)
	thGame, _, _ := sys.threadState(700, 700)
	if thKWin.Scheduler != config.SchedRR || thKWin.RTPriority != 2 ||
		thXWay.Scheduler != config.SchedRR || thXWay.RTPriority != 1 ||
		thGame.Scheduler != config.SchedOther || thGame.Nice != -15 {
		t.Fatalf("ladder mismatch: kwin=%+v xway=%+v game=%+v", thKWin, thXWay, thGame)
	}

	// Step 3: Switch to power-saver (compositor_boost: false) -> full compositor restore!
	powerSrc.Emit("power-saver")
	waitUntil(t, 2*time.Second, "compositor restored on power-saver", func() bool {
		return !comp.Status().Boosted
	})
	thKWin, _, _ = sys.threadState(100, 101)
	thXWay, _, _ = sys.threadState(200, 201)
	if thKWin.Scheduler != config.SchedRR || thKWin.RTPriority != 1 || thXWay.Scheduler != config.SchedOther || thXWay.Nice != 0 {
		t.Fatalf("expected full restore on power-saver, got kwin=%+v xway=%+v", thKWin, thXWay)
	}
}

func TestDryRun_WaylandForceModesAndAutoDetection(t *testing.T) {
	topo := testHybridTopology()
	sys := newFakeSystemWithXWayland(topo.All)
	sys.addProcess(config.ProcessIdentity{PID: 100, Comm: "kwin_wayland"}, nil)
	sys.addProcess(config.ProcessIdentity{PID: 200, Comm: "Xwayland"}, nil)
	// PID 300: detector says XWayland=true, but profile forces wayland: "yes" -> wayland (no XWayland boost).
	sys.setXWaylandClient(300, true)
	sys.addProcess(config.ProcessIdentity{PID: 300, Comm: "forced_wl"}, nil)
	// PID 400: detector says XWayland=false, but profile forces wayland: "no" -> xwayland (boosts XWayland).
	sys.addProcess(config.ProcessIdentity{PID: 400, Comm: "forced_x11"}, nil)

	dir := t.TempDir()
	writeHJSON(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["wl", "x11"]
	}`)
	writeHJSON(t, filepath.Join(dir, "profiles", "defaults", "wl.hjson"), `{
	  wayland: "yes"
	  match: { comm_regex: "^forced_wl$" }
	  general: { scheduler: "OTHER", nice: -20, compositor_boost: true }
	}`)
	writeHJSON(t, filepath.Join(dir, "profiles", "defaults", "x11.hjson"), `{
	  wayland: "no"
	  match: { comm_regex: "^forced_x11$" }
	  general: { scheduler: "OTHER", nice: -20, compositor_boost: true }
	}`)

	cfg, err := config.Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	rep, err := DryRun(cfg, sys, "balanced", 99999)
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	if !rep.NeedCompositorBoost || !rep.NeedXWaylandBoost || rep.DesiredMaxRT != 0 {
		t.Fatalf("unexpected dry-run boost summary: %+v", rep)
	}
	if len(rep.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(rep.Entries))
	}
	if rep.Entries[0].DisplayProtocol != config.DisplayWayland {
		t.Fatalf("forced_wl display = %q, want wayland", rep.Entries[0].DisplayProtocol)
	}
	if rep.Entries[1].DisplayProtocol != config.DisplayXWayland {
		t.Fatalf("forced_x11 display = %q, want xwayland", rep.Entries[1].DisplayProtocol)
	}
}
