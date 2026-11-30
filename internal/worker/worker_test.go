package worker

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

type mockProc struct {
	mu      sync.Mutex
	threads map[int][]procfs.ThreadStat
}

func (m *mockProc) ReadProcess(pid int) (config.ProcessIdentity, error) {
	return config.ProcessIdentity{PID: pid}, nil
}
func (m *mockProc) ListProcesses() ([]config.ProcessIdentity, error) { return nil, nil }
func (m *mockProc) ListThreads(pid int) ([]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var tids []int
	for _, st := range m.threads[pid] {
		tids = append(tids, st.TID)
	}
	return tids, nil
}
func (m *mockProc) ReadThreadStat(pid, tid int) (procfs.ThreadStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, st := range m.threads[pid] {
		if st.TID == tid {
			return st, nil
		}
	}
	return procfs.ThreadStat{}, nil
}
func (m *mockProc) ListThreadStats(pid int) ([]procfs.ThreadStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.threads[pid]), nil
}

func (m *mockProc) addThread(pid int, st procfs.ThreadStat) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.threads[pid] = append(m.threads[pid], st)
}

type mockSyscalls struct {
	mu         sync.Mutex
	proc       *mockProc
	affinities map[int][]int
	setScheds  []int // TIDs whose scheduler changed
}

func (s *mockSyscalls) SetScheduler(tid int, policy uint32, priority int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setScheds = append(s.setScheds, tid)

	// Reflect change into mockProc so Strict Delta-Check sees updated state.
	sched, _ := procfs.LinuxPolicyToScheduler(policy)
	s.proc.mu.Lock()
	defer s.proc.mu.Unlock()
	for pid, list := range s.proc.threads {
		for i := range list {
			if list[i].TID == tid {
				list[i].Scheduler = sched
				list[i].PolicyRaw = policy
				list[i].RTPriority = priority
			}
		}
		s.proc.threads[pid] = list
	}
	return nil
}

func (s *mockSyscalls) SetPriority(tid int, nice int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proc.mu.Lock()
	defer s.proc.mu.Unlock()
	for pid, list := range s.proc.threads {
		for i := range list {
			if list[i].TID == tid {
				list[i].Nice = nice
			}
		}
		s.proc.threads[pid] = list
	}
	return nil
}

func (s *mockSyscalls) GetAffinity(tid int) ([]int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cpus, ok := s.affinities[tid]; ok {
		return slices.Clone(cpus), nil
	}
	return []int{0, 1, 2, 3}, nil
}

func (s *mockSyscalls) SetAffinity(tid int, cpus []int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.affinities[tid] = slices.Clone(cpus)
	return nil
}

func (s *mockSyscalls) GetRTTimeLimit(pid int) (enforcer.Rlimit, error) {
	return enforcer.Rlimit{Cur: enforcer.RlimInfinity, Max: enforcer.RlimInfinity}, nil
}

func (s *mockSyscalls) SetRTTimeLimit(pid int, limit enforcer.Rlimit) error {
	return nil
}

func (s *mockSyscalls) schedCalls() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.setScheds)
}

func TestWorker_RollingForkDebounceAndAckBarrier(t *testing.T) {
	mp := &mockProc{
		threads: map[int][]procfs.ThreadStat{
			500: {
				{PID: 500, TID: 500, Comm: "osu!", Scheduler: config.SchedOther, Nice: 0},
			},
		},
	}
	ms := &mockSyscalls{
		proc:       mp,
		affinities: map[int][]int{500: {0, 1, 2, 3}},
	}
	enf := enforcer.New(mp, ms, config.DefaultProtectedThreads())
	enf.SetSelfPID(99999)

	topo := &topology.Topology{
		All:        []int{0, 1, 2, 3},
		PCoresAll:  []int{0, 1, 2, 3},
		PCoresPhys: []int{0, 2},
	}

	w := New(config.ProcessIdentity{PID: 500, Comm: "osu!"}, enf, topo, nil)
	defer w.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Synchronous ack barrier on initial contract.
	err := w.UpdateContract(ctx, config.Contract{
		ProfileName: "osu",
		Scheduler:   config.SchedFIFO,
		Priority:    1,
		Affinity:    topology.RolePCoresPhys,
		WorkerMode:  config.WorkerRolling,
		DebounceMS:  25,
		ResyncMS:    2000,
	})
	if err != nil {
		t.Fatalf("UpdateContract failed: %v", err)
	}
	if calls := ms.schedCalls(); !slices.Equal(calls, []int{500}) {
		t.Fatalf("expected TID 500 applied synchronously, got %v", calls)
	}

	// Simulate .NET thread pool cloning a new TID 501 + burst of FORK notifications.
	mp.addThread(500, procfs.ThreadStat{
		PID: 500, TID: 501, Comm: ".NET TP Worker", Scheduler: config.SchedOther, Nice: 0,
	})
	for i := 0; i < 10; i++ {
		w.NotifyFork() // Must never block.
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if slices.Contains(ms.schedCalls(), 501) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !slices.Contains(ms.schedCalls(), 501) {
		t.Fatalf("expected rolling worker to promote forked TID 501 after debounce, calls=%v", ms.schedCalls())
	}

	// Verify Stop() makes subsequent UpdateContract return ErrWorkerStopped.
	w.Stop()
	if err := w.UpdateContract(ctx, config.Contract{Scheduler: config.SchedOther}); err != ErrWorkerStopped {
		t.Fatalf("UpdateContract after Stop = %v, want ErrWorkerStopped", err)
	}
}
