package dispatcher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	defaultCPU []int
	log        []syscallRecord
}

func newFakeSystem(allCPUs []int) *fakeSystem {
	return &fakeSystem{
		procs:      make(map[int]config.ProcessIdentity),
		threads:    make(map[int][]procfs.ThreadStat),
		affinities: make(map[int][]int),
		rlimits:    make(map[int]enforcer.Rlimit),
		defaultCPU: slices.Clone(allCPUs),
	}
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
	profDir := filepath.Join(dir, "profiles.d")
	if err := os.MkdirAll(profDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rootCfg := `{
  profiles_dir: "./profiles.d"
  compositor: {
    enabled: true
    scheduler: "RR"
    step: 5
    xwayland_step: 3
    max_priority: 45
  }
  global_caps: [
    {
      when: { power_profile: ["balanced", "power-saver", "unknown"] }
      cap: { scheduler: "OTHER", nice: -10 }
      force_affinity: "all"
      disable_compositor_boost: true
      reason: "no RT outside performance"
    }
  ]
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
  base: {
    scheduler: "FIFO"
    priority: 1
    affinity: "p_cores_phys"
    compositor_boost: true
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
  base: {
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

	enf := enforcer.New(sys, sys, cfg.ProtectedThreads)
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

	enf := enforcer.New(sys, sys, cfg.ProtectedThreads)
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

	enf := enforcer.New(sys, sys, cfg.ProtectedThreads)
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

	enf := enforcer.New(sys, sys, cfg.ProtectedThreads)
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
