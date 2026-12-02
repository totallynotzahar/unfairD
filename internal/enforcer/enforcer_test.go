package enforcer

import (
	"fmt"
	"slices"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

type syscallCall struct {
	Op       string // "setscheduler", "setpriority", "getaffinity", "setaffinity", "getrlimit", "setrlimit"
	TID      int
	PID      int
	Policy   uint32
	Priority int
	Nice     int
	CPUs     []int
	Limit    Rlimit
}

type mockSyscalls struct {
	calls    []syscallCall
	affinity map[int][]int
	rlimits  map[int]Rlimit
}

func newMockSyscalls() *mockSyscalls {
	return &mockSyscalls{
		affinity: make(map[int][]int),
		rlimits:  make(map[int]Rlimit),
	}
}

func (m *mockSyscalls) SetScheduler(tid int, policy uint32, priority int) error {
	m.calls = append(m.calls, syscallCall{Op: "setscheduler", TID: tid, Policy: policy, Priority: priority})
	return nil
}

func (m *mockSyscalls) SetPriority(tid int, nice int) error {
	m.calls = append(m.calls, syscallCall{Op: "setpriority", TID: tid, Nice: nice})
	return nil
}

func (m *mockSyscalls) GetAffinity(tid int) ([]int, error) {
	m.calls = append(m.calls, syscallCall{Op: "getaffinity", TID: tid})
	if cpus, ok := m.affinity[tid]; ok {
		return slices.Clone(cpus), nil
	}
	return []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, nil
}

func (m *mockSyscalls) SetAffinity(tid int, cpus []int) error {
	m.calls = append(m.calls, syscallCall{Op: "setaffinity", TID: tid, CPUs: slices.Clone(cpus)})
	m.affinity[tid] = slices.Clone(cpus)
	return nil
}

func (m *mockSyscalls) GetRTTimeLimit(pid int) (Rlimit, error) {
	m.calls = append(m.calls, syscallCall{Op: "getrlimit", PID: pid})
	if lim, ok := m.rlimits[pid]; ok {
		return lim, nil
	}
	return Rlimit{Cur: RlimInfinity, Max: RlimInfinity}, nil
}

func (m *mockSyscalls) SetRTTimeLimit(pid int, limit Rlimit) error {
	m.calls = append(m.calls, syscallCall{Op: "setrlimit", PID: pid, Limit: limit})
	m.rlimits[pid] = limit
	return nil
}

type mockProcReader struct {
	threads map[int][]procfs.ThreadStat
}

func (m *mockProcReader) ReadProcess(pid int) (config.ProcessIdentity, error) {
	return config.ProcessIdentity{PID: pid}, nil
}
func (m *mockProcReader) ListProcesses() ([]config.ProcessIdentity, error) { return nil, nil }
func (m *mockProcReader) ListThreads(pid int) ([]int, error) {
	stats := m.threads[pid]
	tids := make([]int, 0, len(stats))
	for _, s := range stats {
		tids = append(tids, s.TID)
	}
	return tids, nil
}
func (m *mockProcReader) ReadThreadStat(pid, tid int) (procfs.ThreadStat, error) {
	for _, s := range m.threads[pid] {
		if s.TID == tid {
			return s, nil
		}
	}
	return procfs.ThreadStat{}, fmt.Errorf("not found")
}
func (m *mockProcReader) ListThreadStats(pid int) ([]procfs.ThreadStat, error) {
	return slices.Clone(m.threads[pid]), nil
}

func TestStrictDeltaCheckAndProtectedThreads(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			5000: {
				// Native PipeWire audio thread FF:83 -> must be protected.
				{PID: 5000, TID: 5001, Comm: "PW-osu!", Scheduler: config.SchedFIFO, RTPriority: 83},
				// Native engine thread RR:2 -> must be protected.
				{PID: 5000, TID: 5002, Comm: "osu!-engine", Scheduler: config.SchedRR, RTPriority: 2},
				// Shader thread SCHED_BATCH -> must be protected.
				{PID: 5000, TID: 5003, Comm: "shader_c:sh0", Scheduler: config.SchedBatch, Nice: 19},
				// Already compliant worker thread FF:1 with matching affinity -> 0 write syscalls.
				{PID: 5000, TID: 5004, Comm: ".NET Worker", Scheduler: config.SchedFIFO, RTPriority: 1},
				// Violator worker thread OTHER nice=0 -> must get FF:1 + SCHED_RESET_ON_FORK + p_cores_phys.
				{PID: 5000, TID: 5005, Comm: ".NET ThreadPool", Scheduler: config.SchedOther, Nice: 0},
			},
		},
	}

	ops := newMockSyscalls()
	ops.affinity[5004] = []int{0, 2, 4, 6} // Already pinned to p_cores_phys.
	ops.affinity[5005] = []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}

	enf := New(proc, ops)
	enf.SetSelfPID(9999)

	res, err := enf.ApplyProcess(5000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		CPUs:             []int{0, 2, 4, 6},
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	})
	if err != nil {
		t.Fatalf("ApplyProcess: %v", err)
	}

	if res.TotalThreads != 5 || res.SkippedProtected != 3 || res.SkippedUnchanged != 1 || res.UpdatedThreads != 1 {
		t.Fatalf("unexpected ApplyResult: %+v", res)
	}

	want := []syscallCall{
		{Op: "getrlimit", PID: 5000},
		{Op: "getaffinity", TID: 5004},
		{Op: "setscheduler", TID: 5005, Policy: procfs.SchedFIFO | procfs.SchedResetOnFork, Priority: 1},
		{Op: "getaffinity", TID: 5005},
		{Op: "setaffinity", TID: 5005, CPUs: []int{0, 2, 4, 6}},
	}
	if len(ops.calls) != len(want) {
		t.Fatalf("got %d calls %+v, want %d calls %+v", len(ops.calls), ops.calls, len(want), want)
	}
	for i := range want {
		got := ops.calls[i]
		w := want[i]
		if got.Op != w.Op || got.PID != w.PID || got.TID != w.TID || got.Policy != w.Policy || got.Priority != w.Priority || !slices.Equal(got.CPUs, w.CPUs) {
			t.Fatalf("call[%d] = %+v, want %+v", i, got, w)
		}
	}
}

func TestRevertFromRTToOtherStrictPerTIDOrderAndClearsResetOnFork(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			6000: {
				{PID: 6000, TID: 6001, Comm: "osu!", Scheduler: config.SchedFIFO, RTPriority: 1},
				{PID: 6000, TID: 6002, Comm: ".NET Worker", Scheduler: config.SchedFIFO, RTPriority: 1},
				// Protected native audio thread must remain untouched on revert too.
				{PID: 6000, TID: 6003, Comm: "PW-osu!", Scheduler: config.SchedFIFO, RTPriority: 83},
			},
		},
	}

	ops := newMockSyscalls()
	ops.affinity[6001] = []int{0, 2, 4, 6}
	ops.affinity[6002] = []int{0, 2, 4, 6}

	enf := New(proc, ops)
	enf.SetSelfPID(9999)

	allCPUs := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	res, err := enf.ApplyProcess(6000, ApplyTarget{
		Scheduler:        config.SchedOther,
		Nice:             -20,
		CPUs:             allCPUs,
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	})
	if err != nil {
		t.Fatalf("ApplyProcess revert: %v", err)
	}
	if res.UpdatedThreads != 2 || res.SkippedProtected != 1 {
		t.Fatalf("unexpected revert result: %+v", res)
	}

	want := []syscallCall{
		{Op: "setscheduler", TID: 6001, Policy: procfs.SchedNormal, Priority: 0},
		{Op: "setpriority", TID: 6001, Nice: -20},
		{Op: "getaffinity", TID: 6001},
		{Op: "setaffinity", TID: 6001, CPUs: allCPUs},
		{Op: "setscheduler", TID: 6002, Policy: procfs.SchedNormal, Priority: 0},
		{Op: "setpriority", TID: 6002, Nice: -20},
		{Op: "getaffinity", TID: 6002},
		{Op: "setaffinity", TID: 6002, CPUs: allCPUs},
	}
	if len(ops.calls) != len(want) {
		t.Fatalf("got %d calls %+v, want %d", len(ops.calls), ops.calls, len(want))
	}
	for i := range want {
		got := ops.calls[i]
		w := want[i]
		if got.Op != w.Op || got.TID != w.TID || got.Policy != w.Policy || got.Priority != w.Priority || got.Nice != w.Nice || !slices.Equal(got.CPUs, w.CPUs) {
			t.Fatalf("call[%d] = %+v, want %+v", i, got, w)
		}
		if got.Op == "setscheduler" && (got.Policy&procfs.SchedResetOnFork) != 0 {
			t.Fatalf("call[%d] MUST clear SCHED_RESET_ON_FORK when reverting to SCHED_OTHER", i)
		}
	}
}

func TestProtectedThreadsBypassedWhenRespectProtectedFalse(t *testing.T) {
	ops := newMockSyscalls()
	enf := New(&mockProcReader{}, ops)

	// Thread at RR:2 matches default native rules, but when RespectProtected=false (compositor/manager),
	// Enforcer MUST still boost it.
	st := procfs.ThreadStat{PID: 700, TID: 701, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 2}
	changed, err := enf.ApplyThread(st, ApplyTarget{
		Scheduler:        config.SchedRR,
		Priority:         5,
		RespectProtected: false,
		ThreadRules:      config.DefaultNativeThreads(),
	})
	if err != nil {
		t.Fatalf("ApplyThread: %v", err)
	}
	if !changed || len(ops.calls) != 1 {
		t.Fatalf("expected RR:2 thread to be boosted when RespectProtected=false; changed=%v calls=%+v", changed, ops.calls)
	}
	if ops.calls[0].Policy != (procfs.SchedRR|procfs.SchedResetOnFork) || ops.calls[0].Priority != 5 {
		t.Fatalf("unexpected call: %+v", ops.calls[0])
	}
}

func TestEnforcerSkipsSelfPID(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			1234: {{PID: 1234, TID: 1234, Comm: "unfaird", Scheduler: config.SchedOther, Nice: 0}},
		},
	}
	ops := newMockSyscalls()
	enf := New(proc, ops)
	enf.SetSelfPID(1234)

	res, err := enf.ApplyProcess(1234, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.TotalThreads != 0 || len(ops.calls) != 0 {
		t.Fatalf("enforcer touched self PID! res=%+v calls=%+v", res, ops.calls)
	}
}

func TestRTTimeLimit_RaiseBeforeRT_DeltaCheckRtkitReset_RestoreAfterOther(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			7000: {
				{PID: 7000, TID: 7000, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0},
				{PID: 7000, TID: 7001, Comm: ".NET Worker", Scheduler: config.SchedOther, Nice: 0},
			},
		},
	}

	ops := newMockSyscalls()
	rtkitLimit := Rlimit{Cur: 200_000, Max: 200_000}
	ops.rlimits[7000] = rtkitLimit

	enf := New(proc, ops)
	enf.SetSelfPID(9999)
	enf.SetRTTimeLimitUS(config.DefaultRTTimeLimitUS) // 10s = 10_000_000 us

	// 1. RT entry: MUST raise RLIMIT_RTTIME strictly BEFORE any SetScheduler(FIFO).
	if _, err := enf.ApplyProcess(7000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		CPUs:             []int{0, 2, 4, 6},
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	}); err != nil {
		t.Fatalf("RT entry ApplyProcess: %v", err)
	}

	idxRaise := -1
	idxFirstFIFO := -1
	wantRaised := Rlimit{Cur: 10_000_000, Max: 10_000_000}
	for i, c := range ops.calls {
		if c.Op == "setrlimit" && c.PID == 7000 && c.Limit == wantRaised {
			idxRaise = i
		}
		if c.Op == "setscheduler" && idxFirstFIFO < 0 {
			idxFirstFIFO = i
		}
	}
	if idxRaise < 0 || idxFirstFIFO < 0 || idxRaise >= idxFirstFIFO {
		t.Fatalf("INVARIANT VIOLATION: setrlimit (%d) MUST happen strictly BEFORE first RT setscheduler (%d): %+v",
			idxRaise, idxFirstFIFO, ops.calls)
	}
	if ops.rlimits[7000] != wantRaised {
		t.Fatalf("rlimits[7000] = %+v, want %+v", ops.rlimits[7000], wantRaised)
	}

	proc.threads[7000][0].Scheduler = config.SchedFIFO
	proc.threads[7000][0].RTPriority = 1
	proc.threads[7000][1].Scheduler = config.SchedFIFO
	proc.threads[7000][1].RTPriority = 1

	// 2. Rolling resync while RLIMIT_RTTIME is still 10s -> ZERO setrlimit writes.
	ops.calls = nil
	if _, err := enf.ApplyProcess(7000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		CPUs:             []int{0, 2, 4, 6},
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	}); err != nil {
		t.Fatalf("resync ApplyProcess: %v", err)
	}
	for _, c := range ops.calls {
		if c.Op == "setrlimit" {
			t.Fatalf("unexpected redundant setrlimit write on compliant delta-check: %+v", ops.calls)
		}
	}

	// 3. Simulate rtkit lowering RLIMIT_RTTIME back to 200ms mid-session -> delta-check MUST raise it back to 10s!
	ops.rlimits[7000] = rtkitLimit
	ops.calls = nil
	if _, err := enf.ApplyProcess(7000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		CPUs:             []int{0, 2, 4, 6},
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	}); err != nil {
		t.Fatalf("rtkit-recovery ApplyProcess: %v", err)
	}
	raisedAgain := false
	for _, c := range ops.calls {
		if c.Op == "setrlimit" && c.PID == 7000 && c.Limit == wantRaised {
			raisedAgain = true
		}
	}
	if !raisedAgain || ops.rlimits[7000] != wantRaised {
		t.Fatalf("expected delta-check to re-raise RLIMIT_RTTIME after rtkit reset; calls=%+v rlimit=%+v",
			ops.calls, ops.rlimits[7000])
	}

	// 4. RT exit (revert to SCHED_OTHER): MUST restore original 200ms RLIMIT_RTTIME strictly AFTER thread revert.
	ops.calls = nil
	allCPUs := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	if _, err := enf.ApplyProcess(7000, ApplyTarget{
		Scheduler:        config.SchedOther,
		Nice:             -20,
		CPUs:             allCPUs,
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	}); err != nil {
		t.Fatalf("RT exit ApplyProcess: %v", err)
	}

	idxLastThreadOp := -1
	idxRestore := -1
	for i, c := range ops.calls {
		if c.Op == "setscheduler" || c.Op == "setpriority" || c.Op == "setaffinity" {
			idxLastThreadOp = i
		}
		if c.Op == "setrlimit" && c.PID == 7000 && c.Limit == rtkitLimit {
			idxRestore = i
		}
	}
	if idxLastThreadOp < 0 || idxRestore < 0 || idxRestore <= idxLastThreadOp {
		t.Fatalf("INVARIANT VIOLATION: RLIMIT_RTTIME restore (%d) MUST happen strictly AFTER last thread revert (%d): %+v",
			idxRestore, idxLastThreadOp, ops.calls)
	}
	if ops.rlimits[7000] != rtkitLimit {
		t.Fatalf("rlimits[7000] after RT exit = %+v, want original %+v", ops.rlimits[7000], rtkitLimit)
	}
}

func TestRTTimeLimit_InfinityMode(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			7100: {{PID: 7100, TID: 7100, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0}},
		},
	}
	ops := newMockSyscalls()
	ops.rlimits[7100] = Rlimit{Cur: 200_000, Max: 200_000}

	enf := New(proc, ops)
	enf.SetSelfPID(9999)
	enf.SetRTTimeLimitUS(config.RTTimeLimitInfinity)

	if _, err := enf.ApplyProcess(7100, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		RespectProtected: true,
		ThreadRules:      config.DefaultNativeThreads(),
	}); err != nil {
		t.Fatalf("ApplyProcess infinity: %v", err)
	}
	want := Rlimit{Cur: RlimInfinity, Max: RlimInfinity}
	if ops.rlimits[7100] != want {
		t.Fatalf("rlimits[7100] = %+v, want RLIM_INFINITY (%+v)", ops.rlimits[7100], want)
	}
}

func TestProtectedThreadsMinPriorityProtectsRtkitRR20AndPipeWireWithoutBlockingFF1Revert(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			8000: {
				{PID: 8000, TID: 8001, Comm: "osu!", Scheduler: config.SchedOther, Nice: -20},
				{PID: 8000, TID: 8002, Comm: "data-loop.0", Scheduler: config.SchedFIFO, RTPriority: 83},
				{PID: 8000, TID: 8003, Comm: "pw-high", Scheduler: config.SchedFIFO, RTPriority: 88},
				{PID: 8000, TID: 8004, Comm: "rtkit-fallback", Scheduler: config.SchedRR, RTPriority: 20},
				{PID: 8000, TID: 8005, Comm: "Audio", Scheduler: config.SchedRR, RTPriority: 2},
				{PID: 8000, TID: 8006, Comm: "osu!:disk$0", Scheduler: config.SchedBatch, Nice: 19},
				{PID: 8000, TID: 8007, Comm: "sunshine-style", Scheduler: config.SchedFIFO, RTPriority: 2},
			},
		},
	}

	ops := newMockSyscalls()
	enf := New(proc, ops)
	enf.SetSelfPID(9999)
	rules := config.DefaultProtectedThreads()

	if !IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedFIFO, RTPriority: 50}) {
		t.Fatal("FIFO 50 should be protected by default min_priority=50")
	}
	if !IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedFIFO, RTPriority: 83}) {
		t.Fatal("FIFO 83 should be protected")
	}
	if !IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedRR, RTPriority: 20}) {
		t.Fatal("RR 20 (rtkit fallback) MUST be protected by default min_priority=2")
	}
	if !IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedRR, RTPriority: 2}) {
		t.Fatal("RR 2 (native Audio) MUST be protected")
	}
	if IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedFIFO, RTPriority: 1}) {
		t.Fatal("FIFO 1 (managed osu!) MUST NOT be protected")
	}
	if IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedFIFO, RTPriority: 2}) {
		t.Fatal("FIFO 2 (managed sunshine) MUST NOT be protected")
	}
	if IsProtected(rules, 8000, procfs.ThreadStat{Scheduler: config.SchedRR, RTPriority: 1}) {
		t.Fatal("RR 1 MUST NOT be protected by min_priority=2")
	}

	res, err := enf.ApplyProcess(8000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		CPUs:             []int{0, 2, 4, 6},
		RespectProtected: true,
		ProtectedThreads: rules,
	})
	if err != nil {
		t.Fatalf("ApplyProcess promote: %v", err)
	}
	if res.SkippedProtected != 5 || res.UpdatedThreads != 2 {
		t.Fatalf("unexpected promote result: %+v (want skippedProtected=5 updated=2)", res)
	}
	for _, c := range ops.calls {
		if c.TID >= 8002 && c.TID <= 8006 {
			t.Fatalf("protected native thread TID %d was touched: %+v", c.TID, c)
		}
	}

	// Compositor bypass: RR 20 MUST still be controllable when RespectProtected=false.
	ops.calls = nil
	changed, err := enf.ApplyThread(
		procfs.ThreadStat{PID: 700, TID: 705, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 20},
		ApplyTarget{Scheduler: config.SchedRR, Priority: 25, RespectProtected: false, ProtectedThreads: rules},
	)
	if err != nil || !changed || len(ops.calls) != 1 {
		t.Fatalf("RespectProtected=false should bypass native rules for compositor; changed=%v err=%v calls=%+v", changed, err, ops.calls)
	}
}

func TestNativeThreadUserOverrideSnapshotAndRestore(t *testing.T) {
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			9000: {
				{PID: 9000, TID: 9001, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0},
				{PID: 9000, TID: 9002, Comm: "Audio", Scheduler: config.SchedRR, RTPriority: 2},
				{PID: 9000, TID: 9003, Comm: "data-loop.0", Scheduler: config.SchedFIFO, RTPriority: 83},
			},
		},
	}
	ops := newMockSyscalls()
	enf := New(proc, ops)
	enf.SetSelfPID(9999)

	minFIFO := 50
	minRR := 2
	// User explicitly overrides native RR>=2 to FIFO 5 while keeping FIFO>=50 protected.
	overrideRules := []config.ThreadRule{
		{
			Name:     "rt_audio_fifo",
			Category: config.ThreadCategoryNative,
			Label:    "PipeWire",
			Match:    config.ThreadMatch{Scheduler: config.SchedFIFO, MinPriority: &minFIFO},
			Action:   config.ThreadActionProtect,
		},
		{
			Name:     "rt_audio_rr",
			Category: config.ThreadCategoryNative,
			Label:    "Audio custom priority",
			Match:    config.ThreadMatch{Scheduler: config.SchedRR, MinPriority: &minRR},
			Action:   config.ThreadActionApply,
			Policy:   &config.Policy{Scheduler: config.SchedFIFO, Priority: 5},
		},
	}

	res, err := enf.ApplyProcess(9000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		RespectProtected: true,
		ProtectedThreads: overrideRules,
	})
	if err != nil {
		t.Fatalf("ApplyProcess override: %v", err)
	}
	if res.SkippedProtected != 1 || res.UpdatedThreads != 2 {
		t.Fatalf("unexpected override result: %+v", res)
	}
	if !enf.HasSavedNative(9000) {
		t.Fatal("expected native Audio thread 9002 to be snapshotted before override")
	}
	// Verify TID 9002 got FIFO 5, TID 9001 got FIFO 1, TID 9003 untouched.
	var got9002, got9001 bool
	for _, c := range ops.calls {
		if c.TID == 9003 {
			t.Fatalf("protected PipeWire TID 9003 was touched: %+v", c)
		}
		if c.Op == "setscheduler" && c.TID == 9002 && c.Priority == 5 && c.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) {
			got9002 = true
		}
		if c.Op == "setscheduler" && c.TID == 9001 && c.Priority == 1 && c.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) {
			got9001 = true
		}
	}
	if !got9001 || !got9002 {
		t.Fatalf("expected TID 9001 -> FF 1 and TID 9002 -> FF 5, calls=%+v", ops.calls)
	}

	// Reflect updated state in mockProc and verify rolling resync does NOT flap TID 9002.
	proc.threads[9000][0].Scheduler = config.SchedFIFO
	proc.threads[9000][0].RTPriority = 1
	proc.threads[9000][1].Scheduler = config.SchedFIFO
	proc.threads[9000][1].RTPriority = 5
	ops.calls = nil
	res2, err := enf.ApplyProcess(9000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		RespectProtected: true,
		ProtectedThreads: overrideRules,
	})
	if err != nil {
		t.Fatalf("resync ApplyProcess: %v", err)
	}
	if res2.UpdatedThreads != 0 {
		t.Fatalf("expected 0 writes on compliant rolling resync, got res=%+v calls=%+v", res2, ops.calls)
	}

	// Shutdown/unmatch revert (RestoreNative: true): TID 9002 MUST restore back to native RR 2 (without SCHED_RESET_ON_FORK),
	// while TID 9001 reverts to SCHED_OTHER 0!
	ops.calls = nil
	if _, err := enf.ApplyProcess(9000, ApplyTarget{
		Scheduler:        config.SchedOther,
		Nice:             0,
		RespectProtected: true,
		RestoreNative:    true,
	}); err != nil {
		t.Fatalf("RestoreNative ApplyProcess: %v", err)
	}
	if enf.HasSavedNative(9000) {
		t.Fatal("expected savedNative to be cleared after RestoreNative")
	}
	restored9002 := false
	reverted9001 := false
	for _, c := range ops.calls {
		if c.Op == "setscheduler" && c.TID == 9002 && c.Policy == procfs.SchedRR && c.Priority == 2 {
			restored9002 = true
		}
		if c.Op == "setscheduler" && c.TID == 9001 && c.Policy == procfs.SchedNormal && c.Priority == 0 {
			reverted9001 = true
		}
	}
	if !restored9002 || !reverted9001 {
		t.Fatalf("expected TID 9002 restored to native RR 2 and TID 9001 reverted to OTHER 0; calls=%+v", ops.calls)
	}
}

func TestModel2A_OsuPerThreadSplitAndInspectThreads(t *testing.T) {
	topo := &topology.Topology{
		Hybrid:     true,
		All:        []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
		PCoresAll:  []int{0, 1, 2, 3, 4, 5, 6, 7},
		PCoresPhys: []int{0, 2, 4, 6},
		ECores:     []int{8, 9, 10, 11},
	}

	const pid = 5000
	proc := &mockProcReader{
		threads: map[int][]procfs.ThreadStat{
			pid: {
				{PID: pid, TID: 5000, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0},               // main thread -> critical
				{PID: pid, TID: 5001, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0},               // unnamed aux -> default bg!
				{PID: pid, TID: 5002, Comm: "Draw (GameThrea", Scheduler: config.SchedOther, Nice: 0},    // critical
				{PID: pid, TID: 5003, Comm: "Update (GameThr", Scheduler: config.SchedOther, Nice: 0},    // critical
				{PID: pid, TID: 5004, Comm: "HID System Even", Scheduler: config.SchedOther, Nice: 0},    // critical
				{PID: pid, TID: 5005, Comm: "Audio (GameThre", Scheduler: config.SchedOther, Nice: 0},    // critical (TS)
				{PID: pid, TID: 5006, Comm: "Audio (GameThre", Scheduler: config.SchedRR, RTPriority: 2}, // protected native RR 2
				{PID: pid, TID: 5007, Comm: "data-loop.0", Scheduler: config.SchedFIFO, RTPriority: 83},  // protected native FF 83
				{PID: pid, TID: 5008, Comm: "osu!:disk$0", Scheduler: config.SchedBatch, Nice: 19},       // protected native BATCH
				{PID: pid, TID: 5009, Comm: ".NET BGC", Scheduler: config.SchedOther, Nice: 0},           // gc -> OTHER -15 all
				{PID: pid, TID: 5010, Comm: ".NET Finalizer", Scheduler: config.SchedOther, Nice: 0},     // gc -> OTHER -15 all
				{PID: pid, TID: 5011, Comm: "Satori GC Worke", Scheduler: config.SchedOther, Nice: 0},    // gc -> OTHER -15 all
				{PID: pid, TID: 5012, Comm: "osu!:sh0", Scheduler: config.SchedOther, Nice: 0},           // shader -> default bg OTHER -5 all
				{PID: pid, TID: 5013, Comm: "ThreadedTaskSch", Scheduler: config.SchedOther, Nice: 0},    // default bg OTHER -5 all
			},
		},
	}

	ops := newMockSyscalls()
	ops.rlimits[pid] = Rlimit{Cur: 200_000, Max: 200_000} // simulate rtkit 200ms limit
	enf := New(proc, ops)
	enf.SetSelfPID(99999)

	isMain := true
	n15 := -15
	compTrue := true
	critRule := config.ThreadRule{
		Name:     "critical",
		Category: config.ThreadCategoryCustom,
		Label:    "Critical input & gameplay",
		MatchAny: []config.ThreadMatch{
			{MainThread: &isMain},
			{CommRegex: `^(Draw \(GameThrea|Update \(GameThr|HID System Even|Audio \(GameThre)`},
		},
		Action: config.ThreadActionApply,
		Policy: &config.Policy{
			Scheduler:       config.SchedFIFO,
			Priority:        1,
			Affinity:        topology.RolePCoresPhys,
			CompositorBoost: &compTrue,
		},
	}
	if err := critRule.Compile(); err != nil {
		t.Fatalf("compile critRule: %v", err)
	}
	gcRule := config.ThreadRule{
		Name:     "gc",
		Category: config.ThreadCategoryCustom,
		Label:    "GC & Finalizer",
		Match:    config.ThreadMatch{CommRegex: `^(\.NET BGC|\.NET Finalizer|Satori GC Worke)$`},
		Action:   config.ThreadActionApply,
		Policy:   &config.Policy{Scheduler: config.SchedOther, Nice: &n15, Affinity: topology.RoleAll},
	}
	if err := gcRule.Compile(); err != nil {
		t.Fatalf("compile gcRule: %v", err)
	}

	target := ApplyTarget{
		Scheduler:        config.SchedOther,
		Nice:             -5,
		CPUs:             topo.All,
		AffinityRole:     topology.RoleAll,
		RespectProtected: true,
		ProtectedThreads: config.DefaultProtectedThreads(),
		ThreadRules:      []config.ThreadRule{critRule, gcRule},
		Topo:             topo,
	}

	res, err := enf.ApplyProcess(pid, target)
	if err != nil {
		t.Fatalf("ApplyProcess: %v", err)
	}
	if res.TotalThreads != 14 || res.SkippedProtected != 3 {
		t.Fatalf("unexpected totals: %+v", res)
	}

	// Verify RLIMIT_RTTIME raised strictly BEFORE first RT SetScheduler call.
	idxRlimit := -1
	idxFirstRT := -1
	for i, c := range ops.calls {
		if c.Op == "setrlimit" && idxRlimit < 0 {
			idxRlimit = i
		}
		if c.Op == "setscheduler" && c.Policy == (procfs.SchedFIFO|procfs.SchedResetOnFork) && idxFirstRT < 0 {
			idxFirstRT = i
		}
	}
	if idxRlimit < 0 || idxFirstRT < 0 || idxRlimit >= idxFirstRT {
		t.Fatalf("RLIMIT_RTTIME must be raised before thread_rules RT promotion (rlimit=%d, firstRT=%d)", idxRlimit, idxFirstRT)
	}

	// Check per-TID assignments.
	schedByTID := make(map[int]uint32)
	niceByTID := make(map[int]int)
	cpusByTID := make(map[int][]int)
	for _, c := range ops.calls {
		switch c.Op {
		case "setscheduler":
			schedByTID[c.TID] = c.Policy
		case "setpriority":
			niceByTID[c.TID] = c.Nice
		case "setaffinity":
			cpusByTID[c.TID] = c.CPUs
		}
	}

	// Critical TIDs (5000 main, 5002 Draw, 5003 Update, 5004 HID, 5005 Audio TS) -> FIFO 1 + p_cores_phys.
	for _, tid := range []int{5000, 5002, 5003, 5004, 5005} {
		if schedByTID[tid] != (procfs.SchedFIFO | procfs.SchedResetOnFork) {
			t.Fatalf("critical TID %d expected FIFO|RESET_ON_FORK, got %v", tid, schedByTID[tid])
		}
		if !slices.Equal(cpusByTID[tid], topo.PCoresPhys) {
			t.Fatalf("critical TID %d expected p_cores_phys %v, got %v", tid, topo.PCoresPhys, cpusByTID[tid])
		}
	}
	// Protected native TIDs (5006 Audio RR 2, 5007 PipeWire FF 83, 5008 disk$0 BATCH) -> UNTOUCHED.
	for _, tid := range []int{5006, 5007, 5008} {
		if _, touched := schedByTID[tid]; touched {
			t.Fatalf("protected native TID %d was unexpectedly rescheduled", tid)
		}
		if _, touched := niceByTID[tid]; touched {
			t.Fatalf("protected native TID %d unexpectedly got setpriority", tid)
		}
	}
	// GC/Finalizer TIDs (5009, 5010, 5011) -> OTHER -15, NEVER RT, NEVER p_cores_phys.
	for _, tid := range []int{5009, 5010, 5011} {
		if _, isRT := schedByTID[tid]; isRT {
			t.Fatalf("GC TID %d must NOT enter RT, got %v", tid, schedByTID[tid])
		}
		if niceByTID[tid] != -15 {
			t.Fatalf("GC TID %d expected nice -15, got %d", tid, niceByTID[tid])
		}
	}
	// Background TIDs (5001 unnamed osu! aux TID!=PID, 5012 osu!:sh0, 5013 ThreadedTaskSch) -> OTHER -5!
	for _, tid := range []int{5001, 5012, 5013} {
		if _, isRT := schedByTID[tid]; isRT {
			t.Fatalf("background TID %d must NOT enter RT", tid)
		}
		if niceByTID[tid] != -5 {
			t.Fatalf("background TID %d expected nice -5, got %d", tid, niceByTID[tid])
		}
	}

	// Verify group breakdown stats (including real native priorities on protected groups).
	groupCounts := make(map[string]int)
	groupPolicies := make(map[string]string)
	for _, g := range res.Groups {
		key := g.Kind + ":" + g.Name
		groupCounts[key] = g.Count
		groupPolicies[key] = g.Policy
	}
	if groupCounts["rule:critical"] != 5 || groupCounts["rule:gc"] != 3 || groupCounts["default:default"] != 3 {
		t.Fatalf("unexpected group counts: %+v (groups=%+v)", groupCounts, res.Groups)
	}
	if groupPolicies["protected:rt_audio_fifo"] != "native (FIFO 83)" ||
		groupPolicies["protected:rt_audio_rr"] != "native (RR 2)" ||
		groupPolicies["protected:batch_workers"] != "native (BATCH nice=19)" {
		t.Fatalf("expected live native priorities in protected groups, got %+v", groupPolicies)
	}

	// Verify read-only InspectThreads marks main thread and groups accurately.
	rows, err := enf.InspectThreads(pid, target)
	if err != nil {
		t.Fatalf("InspectThreads: %v", err)
	}
	if len(rows) != 14 {
		t.Fatalf("InspectThreads rows = %d, want 14", len(rows))
	}
	var foundMain, foundAux bool
	for _, r := range rows {
		if r.TID == 5000 && r.IsMain && r.Group == "critical" {
			foundMain = true
		}
		if r.TID == 5001 && !r.IsMain && r.Group == "default" {
			foundAux = true
		}
	}
	if !foundMain || !foundAux {
		t.Fatalf("InspectThreads did not distinguish main osu! (5000) vs aux osu! (5001): %+v", rows)
	}
}
