package enforcer

import (
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

// Rlimit mirrors Linux struct rlimit64 for RLIMIT_RTTIME (values in microseconds).
type Rlimit struct {
	Cur uint64
	Max uint64
}

// RlimInfinity represents Linux RLIM_INFINITY (^uint64(0)).
const RlimInfinity uint64 = config.RTTimeLimitInfinity

// SyscallOps abstracts per-TID Linux scheduling, affinity, and RLIMIT_RTTIME syscalls for unit testing.
type SyscallOps interface {
	SetScheduler(tid int, policy uint32, priority int) error
	SetPriority(tid int, nice int) error
	GetAffinity(tid int) ([]int, error)
	SetAffinity(tid int, cpus []int) error
	GetRTTimeLimit(pid int) (Rlimit, error)
	SetRTTimeLimit(pid int, limit Rlimit) error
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

// Enforcer applies scheduling policies, CPU affinity, and RLIMIT_RTTIME guards with Delta-Check.
type Enforcer struct {
	mu            sync.RWMutex
	proc          procfs.Reader
	ops           SyscallOps
	protected     []config.ProtectedThreadRule
	selfPID       int
	rtTimeLimitUS uint64
	savedRTTimes  map[int]Rlimit // original pre-RT RLIMIT_RTTIME keyed by PID
}

// New creates a production Enforcer with os.Getpid() self-protection and default 10s RLIMIT_RTTIME.
func New(proc procfs.Reader, ops SyscallOps, protected []config.ProtectedThreadRule) *Enforcer {
	return &Enforcer{
		proc:          proc,
		ops:           ops,
		protected:     slices.Clone(protected),
		selfPID:       os.Getpid(),
		rtTimeLimitUS: config.DefaultRTTimeLimitUS,
		savedRTTimes:  make(map[int]Rlimit),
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

// SetRTTimeLimitUS configures the target RLIMIT_RTTIME in microseconds raised before RT promotion.
// Use config.RTTimeLimitInfinity (or RlimInfinity) for RLIM_INFINITY.
func (e *Enforcer) SetRTTimeLimitUS(us uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if us == 0 {
		us = RlimInfinity
	}
	e.rtTimeLimitUS = us
}

// ForgetProcess drops any snapshotted per-PID RLIMIT_RTTIME state (e.g. after process exit).
func (e *Enforcer) ForgetProcess(pid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.savedRTTimes, pid)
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
		if rule.MinPriority != nil && st.RTPriority < *rule.MinPriority {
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

	// RT entry invariant: raise RLIMIT_RTTIME strictly BEFORE promoting any thread to RT
	// (prevents rtkit/PipeWire's 200ms limit from causing kernel SIGKILL exit 137).
	// Also runs on every rolling resync as a delta-check in case rtkit lowers it again.
	if normTarget.Scheduler.IsRT() {
		if err := e.ensureRTTimeLimit(pid); err != nil {
			if procfs.IsNotExist(err) {
				e.ForgetProcess(pid)
				return res, nil
			}
			res.FirstErr = err
			return res, err
		}
	}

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

	// RT exit invariant: restore original RLIMIT_RTTIME strictly AFTER all managed threads
	// have returned to non-RT (SCHED_OTHER / BATCH / IDLE).
	if !normTarget.Scheduler.IsRT() {
		if err := e.restoreRTTimeLimit(pid); err != nil && !procfs.IsNotExist(err) {
			if res.FirstErr == nil {
				res.FirstErr = err
			}
		}
	}

	return res, res.FirstErr
}

// ensureRTTimeLimit raises pid's RLIMIT_RTTIME to at least e.rtTimeLimitUS, snapshotting
// the original limit on first touch only. Performs delta-check to avoid redundant writes
// while catching subsequent drops by rtkit-daemon.
func (e *Enforcer) ensureRTTimeLimit(pid int) error {
	e.mu.RLock()
	desired := e.rtTimeLimitUS
	e.mu.RUnlock()
	if desired == 0 {
		desired = RlimInfinity
	}

	cur, err := e.ops.GetRTTimeLimit(pid)
	if err != nil {
		return err
	}
	if cur.Cur >= desired && cur.Max >= desired {
		return nil
	}

	next := Rlimit{
		Cur: max(cur.Cur, desired),
		Max: max(cur.Max, desired),
	}

	// Snapshot original pre-RT limit only on first touch so later rtkit resets
	// or config reloads never overwrite the true baseline.
	e.mu.Lock()
	_, alreadySaved := e.savedRTTimes[pid]
	if !alreadySaved {
		e.savedRTTimes[pid] = cur
	}
	e.mu.Unlock()

	if err := e.ops.SetRTTimeLimit(pid, next); err != nil {
		if !alreadySaved {
			e.mu.Lock()
			delete(e.savedRTTimes, pid)
			e.mu.Unlock()
		}
		return err
	}
	return nil
}

// restoreRTTimeLimit restores pid's snapshotted RLIMIT_RTTIME if previously raised.
func (e *Enforcer) restoreRTTimeLimit(pid int) error {
	e.mu.Lock()
	orig, ok := e.savedRTTimes[pid]
	if !ok {
		e.mu.Unlock()
		return nil
	}
	delete(e.savedRTTimes, pid)
	e.mu.Unlock()

	cur, err := e.ops.GetRTTimeLimit(pid)
	if err != nil {
		return err
	}
	if cur == orig {
		return nil
	}
	return e.ops.SetRTTimeLimit(pid, orig)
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
