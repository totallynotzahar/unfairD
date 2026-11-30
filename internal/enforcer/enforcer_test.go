package enforcer

import (
	"fmt"
	"slices"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

type syscallCall struct {
	Op       string // "setscheduler", "setpriority", "getaffinity", "setaffinity"
	TID      int
	Policy   uint32
	Priority int
	Nice     int
	CPUs     []int
}

type mockSyscalls struct {
	calls    []syscallCall
	affinity map[int][]int
}

func newMockSyscalls() *mockSyscalls {
	return &mockSyscalls{affinity: make(map[int][]int)}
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

	enf := New(proc, ops, config.DefaultProtectedThreads())
	enf.SetSelfPID(9999)

	res, err := enf.ApplyProcess(5000, ApplyTarget{
		Scheduler:        config.SchedFIFO,
		Priority:         1,
		CPUs:             []int{0, 2, 4, 6},
		RespectProtected: true,
	})
	if err != nil {
		t.Fatalf("ApplyProcess: %v", err)
	}

	if res.TotalThreads != 5 || res.SkippedProtected != 3 || res.SkippedUnchanged != 1 || res.UpdatedThreads != 1 {
		t.Fatalf("unexpected ApplyResult: %+v", res)
	}

	// Verify exact syscalls:
	// - tid 5001, 5002, 5003: ZERO calls at all (protected)
	// - tid 5004: only getaffinity (no setscheduler, no setaffinity)
	// - tid 5005: setscheduler(FIFO | SCHED_RESET_ON_FORK, 1), getaffinity, setaffinity([0,2,4,6])
	want := []syscallCall{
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
		if got.Op != w.Op || got.TID != w.TID || got.Policy != w.Policy || got.Priority != w.Priority || !slices.Equal(got.CPUs, w.CPUs) {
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

	enf := New(proc, ops, config.DefaultProtectedThreads())
	enf.SetSelfPID(9999)

	allCPUs := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	res, err := enf.ApplyProcess(6000, ApplyTarget{
		Scheduler:        config.SchedOther,
		Nice:             -20,
		CPUs:             allCPUs,
		RespectProtected: true,
	})
	if err != nil {
		t.Fatalf("ApplyProcess revert: %v", err)
	}
	if res.UpdatedThreads != 2 || res.SkippedProtected != 1 {
		t.Fatalf("unexpected revert result: %+v", res)
	}

	// Verify STRICT per-TID order:
	// For TID 6001: setscheduler(6001, SCHED_NORMAL [NO SCHED_RESET_ON_FORK], 0) -> setpriority(6001, -20) -> getaffinity -> setaffinity(all)
	// For TID 6002: setscheduler(6002, SCHED_NORMAL [NO SCHED_RESET_ON_FORK], 0) -> setpriority(6002, -20) -> getaffinity -> setaffinity(all)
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
	enf := New(&mockProcReader{}, ops, config.DefaultProtectedThreads())

	// Thread at RR:2 is in protected_threads, but when RespectProtected=false (compositor/manager),
	// Enforcer MUST still boost it.
	st := procfs.ThreadStat{PID: 700, TID: 701, Comm: "kwin_wayland", Scheduler: config.SchedRR, RTPriority: 2}
	changed, err := enf.ApplyThread(st, ApplyTarget{
		Scheduler:        config.SchedRR,
		Priority:         5,
		RespectProtected: false,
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
	enf := New(proc, ops, config.DefaultProtectedThreads())
	enf.SetSelfPID(1234)

	res, err := enf.ApplyProcess(1234, ApplyTarget{Scheduler: config.SchedFIFO, Priority: 1, RespectProtected: true})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.TotalThreads != 0 || len(ops.calls) != 0 {
		t.Fatalf("enforcer touched self PID! res=%+v calls=%+v", res, ops.calls)
	}
}
