package enforcer

import (
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/topology"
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

// SavedNativeThread records the original pre-override scheduling state of a native thread
// modified by a user thread rule (category: "native", action: "apply" or "inherit"),
// so it can be restored accurately when reverting or shutting down.
type SavedNativeThread struct {
	PID        int
	TID        int
	Scheduler  config.Scheduler
	RTPriority int
	Nice       int
	CPUs       []int
}

// ApplyTarget describes the desired OS scheduling state for one or more threads.
type ApplyTarget struct {
	Scheduler        config.Scheduler
	Priority         int
	Nice             int
	CPUs             []int               // Empty means do not inspect or change CPU affinity.
	RespectProtected bool                // True for regular workers; false for compositor/manager.
	ThreadRules      []config.ThreadRule // Per-profile thread rules (nil for compositor/manager).
	Topo             *topology.Topology  // Optional topology used to resolve affinity roles in ThreadRules.
	RestoreNative    bool                // When true, restores any snapshotted native threads of this PID.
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

// Enforcer applies scheduling policies, CPU affinity, per-profile thread rules,
// native thread snapshots, and RLIMIT_RTTIME guards with Strict Delta-Check.
type Enforcer struct {
	mu            sync.RWMutex
	proc          procfs.Reader
	ops           SyscallOps
	selfPID       int
	rtTimeLimitUS uint64
	savedRTTimes  map[int]Rlimit            // original pre-RT RLIMIT_RTTIME keyed by PID
	savedNative   map[int]SavedNativeThread // original pre-override native thread state keyed by TID
}

// New creates a production Enforcer with os.Getpid() self-protection and default 10s RLIMIT_RTTIME.
func New(proc procfs.Reader, ops SyscallOps) *Enforcer {
	return &Enforcer{
		proc:          proc,
		ops:           ops,
		selfPID:       os.Getpid(),
		rtTimeLimitUS: config.DefaultRTTimeLimitUS,
		savedRTTimes:  make(map[int]Rlimit),
		savedNative:   make(map[int]SavedNativeThread),
	}
}

// SetSelfPID overrides the self-protection PID (for deterministic unit tests).
func (e *Enforcer) SetSelfPID(pid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.selfPID = pid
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

// ForgetProcess drops any snapshotted per-PID RLIMIT_RTTIME and per-TID native state
// (e.g. after process exit).
func (e *Enforcer) ForgetProcess(pid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.savedRTTimes, pid)
	for tid, snap := range e.savedNative {
		if snap.PID == pid {
			delete(e.savedNative, tid)
		}
	}
}

// HasSavedNative reports whether pid has any snapshotted native threads that need restoration on revert/shutdown.
func (e *Enforcer) HasSavedNative(pid int) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	for _, snap := range e.savedNative {
		if snap.PID == pid {
			return true
		}
	}
	return false
}

// MatchThreadRule returns the first matching ThreadRule in rules (evaluated top-to-bottom), if any.
func MatchThreadRule(rules []config.ThreadRule, st procfs.ThreadStat) (config.ThreadRule, bool) {
	for _, rule := range rules {
		if rule.Match.Scheduler != "" && st.Scheduler != rule.Match.Scheduler {
			continue
		}
		if rule.Match.Priority != nil && st.RTPriority != *rule.Match.Priority {
			continue
		}
		if rule.Match.MinPriority != nil && st.RTPriority < *rule.Match.MinPriority {
			continue
		}
		if rule.Match.Nice != nil && st.Nice != *rule.Match.Nice {
			continue
		}
		if rule.Match.CommRegex != "" && !rule.Match.MatchesComm(st.Comm) {
			continue
		}
		return rule, true
	}
	return config.ThreadRule{}, false
}

// IsProtected reports whether st matches a ThreadRule with action "protect".
// NOTE: This check is used ONLY for regular workers (RespectProtected=true), never for compositor/manager.
func IsProtected(rules []config.ThreadRule, st procfs.ThreadStat) bool {
	rule, ok := MatchThreadRule(rules, st)
	return ok && rule.EffectiveAction() == config.ThreadActionProtect
}

// ApplyProcess enumerates every TID of pid and applies target (plus per-profile ThreadRules)
// per TID with Strict Delta-Check.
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

	// Determine whether this apply pass promotes any thread to RT (main policy or an apply rule).
	needsRT := !normTarget.RestoreNative && (normTarget.Scheduler.IsRT() || hasRTApplyRule(normTarget.ThreadRules))

	// RT entry invariant: raise RLIMIT_RTTIME strictly BEFORE promoting any thread to RT
	// (prevents rtkit/PipeWire's 200ms limit from causing kernel SIGKILL exit 137).
	// Also runs on every rolling resync as a delta-check in case rtkit lowers it again.
	if needsRT {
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
		saved, hasSaved := e.getSavedNative(st.TID)

		// Explicit revert/shutdown pass: restore any modified native thread back to its exact
		// pre-override snapshot instead of forcing it to SCHED_OTHER 0.
		if normTarget.RestoreNative && hasSaved {
			changed, err := e.restoreNativeThread(st, saved)
			e.deleteSavedNative(st.TID)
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
			continue
		}

		if normTarget.RespectProtected && len(normTarget.ThreadRules) > 0 {
			// Match against original native state if this TID was previously overridden by us,
			// so rolling resyncs stay deterministic and config reloads back to "protect" restore cleanly.
			matchStat := st
			if hasSaved {
				matchStat.Scheduler = saved.Scheduler
				matchStat.RTPriority = saved.RTPriority
				matchStat.Nice = saved.Nice
			}

			if rule, matched := MatchThreadRule(normTarget.ThreadRules, matchStat); matched {
				action := rule.EffectiveAction()
				switch action {
				case config.ThreadActionProtect:
					if hasSaved {
						// User switched this native rule back to protect (e.g. via reload): restore original state!
						changed, err := e.restoreNativeThread(st, saved)
						e.deleteSavedNative(st.TID)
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
						}
					}
					res.SkippedProtected++
					continue

				case config.ThreadActionInherit:
					if rule.EffectiveCategory() == config.ThreadCategoryNative && !hasSaved {
						e.snapshotNativeThread(pid, st)
					}
					e.applySingleThread(st, ApplyTarget{
						Scheduler:        normTarget.Scheduler,
						Priority:         normTarget.Priority,
						Nice:             normTarget.Nice,
						CPUs:             normTarget.CPUs,
						RespectProtected: false,
					}, &res)
					continue

				case config.ThreadActionApply:
					if rule.Policy == nil {
						res.SkippedProtected++
						continue
					}
					if rule.EffectiveCategory() == config.ThreadCategoryNative && !hasSaved {
						e.snapshotNativeThread(pid, st)
					}
					ruleTarget := buildThreadPolicyTarget(*rule.Policy, normTarget.Topo)
					e.applySingleThread(st, ruleTarget, &res)
					continue
				}
			} else if hasSaved {
				// Previously overridden native thread no longer matches any rule (e.g. rule removed):
				// restore it safely from snapshot before moving on.
				changed, err := e.restoreNativeThread(st, saved)
				e.deleteSavedNative(st.TID)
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
				continue
			}
		}

		e.applySingleThread(st, ApplyTarget{
			Scheduler:        normTarget.Scheduler,
			Priority:         normTarget.Priority,
			Nice:             normTarget.Nice,
			CPUs:             normTarget.CPUs,
			RespectProtected: false,
		}, &res)
	}

	// Clean up any savedNative entries for TIDs that vanished from /proc/<pid>/task/.
	if normTarget.RestoreNative {
		e.clearSavedNativeForPID(pid)
	}

	// RT exit invariant: restore original RLIMIT_RTTIME strictly AFTER all managed threads
	// have returned to non-RT (SCHED_OTHER / BATCH / IDLE).
	if !needsRT {
		if err := e.restoreRTTimeLimit(pid); err != nil && !procfs.IsNotExist(err) {
			if res.FirstErr == nil {
				res.FirstErr = err
			}
		}
	}

	return res, res.FirstErr
}

func (e *Enforcer) applySingleThread(st procfs.ThreadStat, target ApplyTarget, res *ApplyResult) {
	changed, err := e.ApplyThread(st, target)
	if err != nil {
		if procfs.IsNotExist(err) {
			res.VanishedThreads++
			return
		}
		if res.FirstErr == nil {
			res.FirstErr = err
		}
		return
	}
	if changed {
		res.UpdatedThreads++
	} else {
		res.SkippedUnchanged++
	}
}

func buildThreadPolicyTarget(pol config.Policy, topo *topology.Topology) ApplyTarget {
	sched := pol.Scheduler
	if sched == "" {
		sched = config.SchedOther
	}
	var cpus []int
	if topo != nil && pol.Affinity != "" {
		if resolved, _, err := topo.Resolve(pol.Affinity); err == nil {
			cpus = slices.Clone(resolved)
			slices.Sort(cpus)
			cpus = slices.Compact(cpus)
		}
	}
	return ApplyTarget{
		Scheduler:        sched,
		Priority:         pol.Priority,
		Nice:             pol.NiceValue(),
		CPUs:             cpus,
		RespectProtected: false,
	}
}

func hasRTApplyRule(rules []config.ThreadRule) bool {
	for _, r := range rules {
		if r.EffectiveAction() == config.ThreadActionApply && r.Policy != nil && r.Policy.Scheduler.IsRT() {
			return true
		}
	}
	return false
}

func (e *Enforcer) getSavedNative(tid int) (SavedNativeThread, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	snap, ok := e.savedNative[tid]
	return snap, ok
}

func (e *Enforcer) deleteSavedNative(tid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.savedNative, tid)
}

func (e *Enforcer) clearSavedNativeForPID(pid int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for tid, snap := range e.savedNative {
		if snap.PID == pid {
			delete(e.savedNative, tid)
		}
	}
}

func (e *Enforcer) snapshotNativeThread(pid int, st procfs.ThreadStat) {
	var origCPUs []int
	if cpus, err := e.ops.GetAffinity(st.TID); err == nil && len(cpus) > 0 {
		origCPUs = slices.Clone(cpus)
		slices.Sort(origCPUs)
		origCPUs = slices.Compact(origCPUs)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, exists := e.savedNative[st.TID]; !exists {
		e.savedNative[st.TID] = SavedNativeThread{
			PID:        pid,
			TID:        st.TID,
			Scheduler:  st.Scheduler,
			RTPriority: st.RTPriority,
			Nice:       st.Nice,
			CPUs:       origCPUs,
		}
	}
}

func (e *Enforcer) restoreNativeThread(st procfs.ThreadStat, snap SavedNativeThread) (bool, error) {
	// Restore exact original scheduler/priority/nice/affinity.
	// Note: for native RT restoration, do NOT force SCHED_RESET_ON_FORK so native audio/engine
	// threads regain their original kernel behavior cleanly.
	sched := snap.Scheduler
	if sched == "" {
		sched = config.SchedOther
	}
	linuxPolicy, err := procfs.SchedulerToLinuxPolicy(sched)
	if err != nil {
		return false, err
	}

	changed := false
	if sched.IsRT() {
		if st.Scheduler != sched || st.RTPriority != snap.RTPriority {
			if err := e.ops.SetScheduler(st.TID, linuxPolicy, snap.RTPriority); err != nil {
				return changed, err
			}
			changed = true
		}
	} else {
		if st.Scheduler != sched {
			if err := e.ops.SetScheduler(st.TID, linuxPolicy, 0); err != nil {
				return changed, err
			}
			changed = true
			if sched == config.SchedOther || sched == config.SchedBatch {
				if err := e.ops.SetPriority(st.TID, snap.Nice); err != nil {
					return changed, err
				}
			}
		} else if (sched == config.SchedOther || sched == config.SchedBatch) && st.Nice != snap.Nice {
			if err := e.ops.SetPriority(st.TID, snap.Nice); err != nil {
				return changed, err
			}
			changed = true
		}
	}

	if len(snap.CPUs) > 0 {
		curCPUs, err := e.ops.GetAffinity(st.TID)
		if err != nil {
			return changed, err
		}
		slices.Sort(curCPUs)
		if !slices.Equal(curCPUs, snap.CPUs) {
			if err := e.ops.SetAffinity(st.TID, snap.CPUs); err != nil {
				return changed, err
			}
			changed = true
		}
	}

	return changed, nil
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
	if target.RespectProtected && IsProtected(target.ThreadRules, st) {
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
