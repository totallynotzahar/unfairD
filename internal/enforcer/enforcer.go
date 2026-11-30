package enforcer

import (
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

// SyscallOps abstracts per-TID Linux scheduling and affinity syscalls for unit testing.
type SyscallOps interface {
	SetScheduler(tid int, policy uint32, priority int) error
	SetPriority(tid int, nice int) error
	GetAffinity(tid int) ([]int, error)
	SetAffinity(tid int, cpus []int) error
}

// ApplyTarget describes the desired OS scheduling state for one or more threads.
type ApplyTarget struct {
	Scheduler        config.Scheduler
	Priority         int
	Nice             int
	CPUs             []int // Empty means do not inspect or change CPU affinity.
	RespectProtected bool  // True for regular workers; false for compositor/manager.
}

// ApplyResult summarizes what Strict Delta-Check changed for a process.
type ApplyResult struct {
	TotalThreads     int
	UpdatedThreads   int
	SkippedProtected int
	SkippedUnchanged int
	VanishedThreads  int
	FirstErr         error
}

// Enforcer applies scheduling policies and CPU affinity strictly per TID with Delta-Check.
type Enforcer struct {
	mu        sync.RWMutex
	proc      procfs.Reader
	ops       SyscallOps
	protected []config.ProtectedThreadRule
	selfPID   int
}

// New creates a production Enforcer with os.Getpid() self-protection.
func New(proc procfs.Reader, ops SyscallOps, protected []config.ProtectedThreadRule) *Enforcer {
	return &Enforcer{
		proc:      proc,
		ops:       ops,
		protected: slices.Clone(protected),
		selfPID:   os.Getpid(),
	}
}

// SetSelfPID overrides the self-protection PID (for deterministic unit tests).
func (e *Enforcer) SetSelfPID(pid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.selfPID = pid
}

// SetProtected updates the worker protected-thread whitelist (e.g. on config reload).
func (e *Enforcer) SetProtected(rules []config.ProtectedThreadRule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.protected = slices.Clone(rules)
}

// IsProtected reports whether st matches any configured protected_threads rule.
// NOTE: This check is used ONLY for regular workers (RespectProtected=true), never for compositor/manager.
func (e *Enforcer) IsProtected(st procfs.ThreadStat) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, rule := range e.protected {
		if st.Scheduler != rule.Scheduler {
			continue
		}
		if rule.Priority != nil && st.RTPriority != *rule.Priority {
			continue
		}
		if rule.Nice != nil && st.Nice != *rule.Nice {
			continue
		}
		return true
	}
	return false
}

// ApplyProcess enumerates every TID of pid and applies target per TID with Strict Delta-Check.
func (e *Enforcer) ApplyProcess(pid int, target ApplyTarget) (ApplyResult, error) {
	var res ApplyResult
	e.mu.RLock()
	selfPID := e.selfPID
	e.mu.RUnlock()
	if pid <= 0 || (selfPID > 0 && pid == selfPID) {
		return res, nil
	}

	stats, err := e.proc.ListThreadStats(pid)
	if err != nil {
		if procfs.IsNotExist(err) {
			return res, nil
		}
		return res, fmt.Errorf("enforcer: list threads for pid %d: %w", pid, err)
	}

	var targetCPUs []int
	if len(target.CPUs) > 0 {
		targetCPUs = slices.Clone(target.CPUs)
		slices.Sort(targetCPUs)
		targetCPUs = slices.Compact(targetCPUs)
	}
	normTarget := target
	normTarget.CPUs = targetCPUs

	res.TotalThreads = len(stats)
	for _, st := range stats {
		if normTarget.RespectProtected && e.IsProtected(st) {
			res.SkippedProtected++
			continue
		}

		changed, err := e.ApplyThread(st, normTarget)
		if err != nil {
			if procfs.IsNotExist(err) {
				res.VanishedThreads++
				continue
			}
			if res.FirstErr == nil {
				res.FirstErr = err
			}
			continue
		}
		if changed {
			res.UpdatedThreads++
		} else {
			res.SkippedUnchanged++
		}
	}

	return res, res.FirstErr
}

// ApplyThread applies target to a single TID using Strict Delta-Check.
// Invariants enforced:
//   - RT policies always set SCHED_RESET_ON_FORK.
//   - Reverting from RT (or any different class) to SCHED_OTHER calls
//     sched_setscheduler(tid, SCHED_OTHER, 0) FIRST (clearing SCHED_RESET_ON_FORK),
//     followed strictly by setpriority(PRIO_PROCESS, tid, nice).
//   - All calls target the exact tid.
func (e *Enforcer) ApplyThread(st procfs.ThreadStat, target ApplyTarget) (bool, error) {
	if target.RespectProtected && e.IsProtected(st) {
		return false, nil
	}

	sched := target.Scheduler
	if sched == "" {
		sched = config.SchedOther
	}
	linuxPolicy, err := procfs.SchedulerToLinuxPolicy(sched)
	if err != nil {
		return false, err
	}

	changed := false

	if sched.IsRT() {
		// RT class: Strict Delta-Check on scheduler class and RT priority.
		if st.Scheduler != sched || st.RTPriority != target.Priority {
			if err := e.ops.SetScheduler(st.TID, linuxPolicy|procfs.SchedResetOnFork, target.Priority); err != nil {
				return changed, err
			}
			changed = true
		}
	} else {
		// Non-RT class (OTHER / BATCH / IDLE).
		if st.Scheduler != sched {
			// STRICT ORDER:
			// 1. sched_setscheduler(tid, SCHED_OTHER/BATCH/IDLE, 0) WITHOUT SCHED_RESET_ON_FORK.
			if err := e.ops.SetScheduler(st.TID, linuxPolicy, 0); err != nil {
				return changed, err
			}
			changed = true

			// 2. setpriority(PRIO_PROCESS, tid, nice) immediately after scheduler switch.
			if sched == config.SchedOther || sched == config.SchedBatch {
				if err := e.ops.SetPriority(st.TID, target.Nice); err != nil {
					return changed, err
				}
			}
		} else if (sched == config.SchedOther || sched == config.SchedBatch) && st.Nice != target.Nice {
			// Already in target non-RT class; only nice differs.
			if err := e.ops.SetPriority(st.TID, target.Nice); err != nil {
				return changed, err
			}
			changed = true
		}
	}

	// Optional per-TID CPU affinity enforcement with delta-check.
	if len(target.CPUs) > 0 {
		wantCPUs := slices.Clone(target.CPUs)
		slices.Sort(wantCPUs)
		wantCPUs = slices.Compact(wantCPUs)

		curCPUs, err := e.ops.GetAffinity(st.TID)
		if err != nil {
			return changed, err
		}
		slices.Sort(curCPUs)
		if !slices.Equal(curCPUs, wantCPUs) {
			if err := e.ops.SetAffinity(st.TID, wantCPUs); err != nil {
				return changed, err
			}
			changed = true
		}
	}

	return changed, nil
}
