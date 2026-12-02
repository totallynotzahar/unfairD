package enforcer

import (
	"fmt"
	"os"
	"slices"
	"strings"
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
	AffinityRole     topology.Role       // Optional semantic role name for UI/group reporting.
	RespectProtected bool                // True for regular workers; false for compositor/manager.
	ProtectedThreads []config.ThreadRule // Per-profile native/protected thread rules (evaluated FIRST).
	ThreadRules      []config.ThreadRule // Per-profile custom tuned thread rules (evaluated AFTER ProtectedThreads).
	Topo             *topology.Topology  // Optional topology used to resolve affinity roles in rules.
	RestoreNative    bool                // When true, restores any snapshotted native threads of this PID.
}

// ThreadGroupStat summarizes how many threads fell into a specific scheduling group.
type ThreadGroupStat struct {
	Name   string `json:"name"`
	Label  string `json:"label,omitempty"`
	Kind   string `json:"kind"`   // "protected", "rule", or "default"
	Action string `json:"action"` // "protect", "apply", or "inherit"
	Policy string `json:"policy,omitempty"`
	Count  int    `json:"count"`
}

// ThreadInspection captures live per-TID scheduling state and matched rule for CLI/UI inspection.
type ThreadInspection struct {
	TID          int              `json:"tid"`
	Comm         string           `json:"comm"`
	IsMain       bool             `json:"is_main,omitempty"`
	CurrentSched config.Scheduler `json:"current_sched"`
	CurrentPrio  int              `json:"current_prio,omitempty"`
	CurrentNice  int              `json:"current_nice,omitempty"`
	CurrentCPUs  []int            `json:"current_cpus,omitempty"`
	Group        string           `json:"group"`
	GroupKind    string           `json:"group_kind"` // "protected", "rule", or "default"
	Action       string           `json:"action"`     // "protect", "apply", or "inherit"
	TargetPolicy string           `json:"target_policy,omitempty"`
}

// ApplyResult summarizes what Strict Delta-Check changed for a process.
type ApplyResult struct {
	TotalThreads     int               `json:"total_threads"`
	UpdatedThreads   int               `json:"updated_threads"`
	SkippedProtected int               `json:"skipped_protected"`
	SkippedUnchanged int               `json:"skipped_unchanged"`
	VanishedThreads  int               `json:"vanished_threads"`
	Groups           []ThreadGroupStat `json:"groups,omitempty"`
	FirstErr         error             `json:"-"`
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

// MatchThreadRule returns the first matching enabled ThreadRule in rules (evaluated top-to-bottom), if any.
func MatchThreadRule(rules []config.ThreadRule, pid int, st procfs.ThreadStat) (config.ThreadRule, bool) {
	isMain := pid > 0 && st.TID == pid
	for _, rule := range rules {
		if !rule.IsEnabled() {
			continue
		}
		matchers := rule.Matchers()
		for _, m := range matchers {
			if matchSingleThreadCriteria(m, isMain, st) {
				return rule, true
			}
		}
	}
	return config.ThreadRule{}, false
}

func matchSingleThreadCriteria(m config.ThreadMatch, isMain bool, st procfs.ThreadStat) bool {
	if m.Scheduler != "" && st.Scheduler != m.Scheduler {
		return false
	}
	if m.Priority != nil && st.RTPriority != *m.Priority {
		return false
	}
	if m.MinPriority != nil && st.RTPriority < *m.MinPriority {
		return false
	}
	if m.Nice != nil && st.Nice != *m.Nice {
		return false
	}
	if m.CommRegex != "" && !m.MatchesComm(st.Comm) {
		return false
	}
	if m.MainThread != nil && isMain != *m.MainThread {
		return false
	}
	return true
}

// IsProtected reports whether st matches a ThreadRule with action "protect".
// NOTE: This check is used ONLY for regular workers (RespectProtected=true), never for compositor/manager.
func IsProtected(rules []config.ThreadRule, pid int, st procfs.ThreadStat) bool {
	rule, ok := MatchThreadRule(rules, pid, st)
	return ok && rule.EffectiveAction() == config.ThreadActionProtect
}

// ApplyProcess enumerates every TID of pid and applies target (plus per-profile ProtectedThreads
// and ThreadRules) per TID with Strict Delta-Check.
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

	// Determine whether this apply pass promotes any thread to RT (process baseline or any apply rule).
	needsRT := !normTarget.RestoreNative &&
		(normTarget.Scheduler.IsRT() || hasRTApplyRule(normTarget.ProtectedThreads) || hasRTApplyRule(normTarget.ThreadRules))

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

	tracker := newGroupTracker()
	defaultPolSummary := formatApplyTargetSummary(normTarget)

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

		if normTarget.RespectProtected {
			// Match protected_threads FIRST against original native state if previously overridden,
			// so rolling resyncs stay deterministic and config reloads back to "protect" restore cleanly.
			matchStat := st
			if hasSaved {
				matchStat.Scheduler = saved.Scheduler
				matchStat.RTPriority = saved.RTPriority
				matchStat.Nice = saved.Nice
			}

			if rule, matched := MatchThreadRule(normTarget.ProtectedThreads, pid, matchStat); matched {
				action := rule.EffectiveAction()
				switch action {
				case config.ThreadActionProtect:
					if hasSaved {
						// User switched this protected rule back to protect (e.g. via reload): restore original state!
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
					tracker.addNative(rule.DisplayName(), rule.Label, "protected", string(action), "native", formatNativeThreadSched(st))
					continue

				case config.ThreadActionInherit:
					if !hasSaved {
						e.snapshotNativeThread(pid, st)
					}
					e.applySingleThread(st, ApplyTarget{
						Scheduler:        normTarget.Scheduler,
						Priority:         normTarget.Priority,
						Nice:             normTarget.Nice,
						CPUs:             normTarget.CPUs,
						RespectProtected: false,
					}, &res)
					tracker.add(rule.DisplayName(), rule.Label, "protected", string(action), defaultPolSummary)
					continue

				case config.ThreadActionApply:
					pol := effectiveRulePolicy(rule)
					if pol == nil {
						res.SkippedProtected++
						tracker.addNative(rule.DisplayName(), rule.Label, "protected", string(config.ThreadActionProtect), "native", formatNativeThreadSched(st))
						continue
					}
					if !hasSaved {
						e.snapshotNativeThread(pid, st)
					}
					ruleTarget := buildThreadPolicyTarget(*pol, normTarget.Topo)
					e.applySingleThread(st, ruleTarget, &res)
					tracker.add(rule.DisplayName(), rule.Label, "protected", string(action), pol.String())
					continue
				}
			} else if hasSaved {
				// Previously overridden native thread no longer matches any protected rule (e.g. rule removed):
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

			// Evaluate custom per-profile thread_rules AFTER protected_threads.
			if rule, matched := MatchThreadRule(normTarget.ThreadRules, pid, st); matched {
				action := rule.EffectiveAction()
				switch action {
				case config.ThreadActionProtect:
					res.SkippedProtected++
					tracker.addNative(rule.DisplayName(), rule.Label, "rule", string(action), "untouched", formatNativeThreadSched(st))
					continue

				case config.ThreadActionInherit:
					e.applySingleThread(st, ApplyTarget{
						Scheduler:        normTarget.Scheduler,
						Priority:         normTarget.Priority,
						Nice:             normTarget.Nice,
						CPUs:             normTarget.CPUs,
						RespectProtected: false,
					}, &res)
					tracker.add(rule.DisplayName(), rule.Label, "rule", string(action), defaultPolSummary)
					continue

				case config.ThreadActionApply:
					pol := effectiveRulePolicy(rule)
					if pol == nil {
						e.applySingleThread(st, ApplyTarget{
							Scheduler:        normTarget.Scheduler,
							Priority:         normTarget.Priority,
							Nice:             normTarget.Nice,
							CPUs:             normTarget.CPUs,
							RespectProtected: false,
						}, &res)
						tracker.add(rule.DisplayName(), rule.Label, "rule", string(config.ThreadActionInherit), defaultPolSummary)
						continue
					}
					ruleTarget := buildThreadPolicyTarget(*pol, normTarget.Topo)
					e.applySingleThread(st, ruleTarget, &res)
					tracker.add(rule.DisplayName(), rule.Label, "rule", string(action), pol.String())
					continue
				}
			}
		}

		e.applySingleThread(st, ApplyTarget{
			Scheduler:        normTarget.Scheduler,
			Priority:         normTarget.Priority,
			Nice:             normTarget.Nice,
			CPUs:             normTarget.CPUs,
			RespectProtected: false,
		}, &res)
		tracker.add("default", "Process baseline policy", "default", string(config.ThreadActionApply), defaultPolSummary)
	}

	res.Groups = tracker.build()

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

// InspectThreads performs a strictly read-only evaluation of every live TID of pid
// against target's ProtectedThreads, ThreadRules, and baseline policy.
func (e *Enforcer) InspectThreads(pid int, target ApplyTarget) ([]ThreadInspection, error) {
	if pid <= 0 {
		return nil, nil
	}
	stats, err := e.proc.ListThreadStats(pid)
	if err != nil {
		if procfs.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("enforcer: inspect threads for pid %d: %w", pid, err)
	}

	defaultPolSummary := formatApplyTargetSummary(target)
	rows := make([]ThreadInspection, 0, len(stats))
	for _, st := range stats {
		var curCPUs []int
		if e.ops != nil {
			if cpus, err := e.ops.GetAffinity(st.TID); err == nil {
				curCPUs = slices.Clone(cpus)
				slices.Sort(curCPUs)
			}
		}

		row := ThreadInspection{
			TID:          st.TID,
			Comm:         st.Comm,
			IsMain:       st.TID == pid,
			CurrentSched: st.Scheduler,
			CurrentPrio:  st.RTPriority,
			CurrentNice:  st.Nice,
			CurrentCPUs:  curCPUs,
			Group:        "default",
			GroupKind:    "default",
			Action:       string(config.ThreadActionApply),
			TargetPolicy: defaultPolSummary,
		}

		if target.RespectProtected {
			matchStat := st
			if saved, hasSaved := e.getSavedNative(st.TID); hasSaved {
				matchStat.Scheduler = saved.Scheduler
				matchStat.RTPriority = saved.RTPriority
				matchStat.Nice = saved.Nice
			}

			if rule, matched := MatchThreadRule(target.ProtectedThreads, pid, matchStat); matched {
				act := rule.EffectiveAction()
				row.Group = rule.DisplayName()
				row.GroupKind = "protected"
				row.Action = string(act)
				switch act {
				case config.ThreadActionProtect:
					row.TargetPolicy = fmt.Sprintf("native (%s)", formatNativeThreadSched(st))
				case config.ThreadActionInherit:
					row.TargetPolicy = defaultPolSummary
				case config.ThreadActionApply:
					if pol := effectiveRulePolicy(rule); pol != nil {
						row.TargetPolicy = pol.String()
					}
				}
			} else if rule, matched := MatchThreadRule(target.ThreadRules, pid, st); matched {
				act := rule.EffectiveAction()
				row.Group = rule.DisplayName()
				row.GroupKind = "rule"
				row.Action = string(act)
				switch act {
				case config.ThreadActionProtect:
					row.TargetPolicy = fmt.Sprintf("untouched (%s)", formatNativeThreadSched(st))
				case config.ThreadActionInherit:
					row.TargetPolicy = defaultPolSummary
				case config.ThreadActionApply:
					if pol := effectiveRulePolicy(rule); pol != nil {
						row.TargetPolicy = pol.String()
					}
				}
			}
		}

		rows = append(rows, row)
	}

	kindOrder := func(k string) int {
		switch k {
		case "protected":
			return 0
		case "rule":
			return 1
		default:
			return 2
		}
	}
	slices.SortStableFunc(rows, func(a, b ThreadInspection) int {
		if ka, kb := kindOrder(a.GroupKind), kindOrder(b.GroupKind); ka != kb {
			return ka - kb
		}
		if a.Group != b.Group {
			return strings.Compare(a.Group, b.Group)
		}
		if a.IsMain != b.IsMain {
			if a.IsMain {
				return -1
			}
			return 1
		}
		return a.TID - b.TID
	})

	return rows, nil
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

func effectiveRulePolicy(r config.ThreadRule) *config.Policy {
	if r.Policy != nil {
		return r.Policy
	}
	return r.General
}

func hasRTApplyRule(rules []config.ThreadRule) bool {
	for _, r := range rules {
		if !r.IsEnabled() || r.EffectiveAction() != config.ThreadActionApply {
			continue
		}
		if pol := effectiveRulePolicy(r); pol != nil && pol.Scheduler.IsRT() {
			return true
		}
	}
	return false
}

func formatApplyTargetSummary(t ApplyTarget) string {
	sched := t.Scheduler
	if sched == "" {
		sched = config.SchedOther
	}
	var nicePtr *int
	if !sched.IsRT() && sched != config.SchedIdle {
		n := t.Nice
		nicePtr = &n
	}
	return config.Policy{
		Scheduler: sched,
		Priority:  t.Priority,
		Nice:      nicePtr,
		Affinity:  t.AffinityRole,
	}.String()
}

func formatNativeThreadSched(st procfs.ThreadStat) string {
	sched := st.Scheduler
	if sched == "" {
		sched = config.SchedOther
	}
	switch {
	case sched.IsRT():
		return fmt.Sprintf("%s %d", sched, st.RTPriority)
	case sched == config.SchedOther || sched == config.SchedBatch:
		return fmt.Sprintf("%s nice=%d", sched, st.Nice)
	default:
		return string(sched)
	}
}

type groupTracker struct {
	order       []string
	items       map[string]*ThreadGroupStat
	nativeBase  map[string]string
	nativeSeen  map[string][]string
}

func newGroupTracker() *groupTracker {
	return &groupTracker{
		items:      make(map[string]*ThreadGroupStat),
		nativeBase: make(map[string]string),
		nativeSeen: make(map[string][]string),
	}
}

func (g *groupTracker) add(name, label, kind, action, policy string) {
	key := kind + ":" + name
	if st, ok := g.items[key]; ok {
		st.Count++
		return
	}
	g.order = append(g.order, key)
	g.items[key] = &ThreadGroupStat{
		Name:   name,
		Label:  label,
		Kind:   kind,
		Action: action,
		Policy: policy,
		Count:  1,
	}
}

func (g *groupTracker) addNative(name, label, kind, action, basePrefix, liveSched string) {
	key := kind + ":" + name
	g.add(name, label, kind, action, basePrefix)
	g.nativeBase[key] = basePrefix
	if liveSched != "" && !slices.Contains(g.nativeSeen[key], liveSched) {
		g.nativeSeen[key] = append(g.nativeSeen[key], liveSched)
	}
}

func (g *groupTracker) build() []ThreadGroupStat {
	if len(g.order) == 0 {
		return nil
	}
	out := make([]ThreadGroupStat, 0, len(g.order))
	for _, key := range g.order {
		st := *g.items[key]
		if seen := g.nativeSeen[key]; len(seen) > 0 {
			sorted := slices.Clone(seen)
			slices.Sort(sorted)
			st.Policy = fmt.Sprintf("%s (%s)", g.nativeBase[key], strings.Join(sorted, ", "))
		}
		out = append(out, st)
	}
	kindRank := func(k string) int {
		switch k {
		case "rule":
			return 0
		case "default":
			return 1
		case "protected":
			return 2
		default:
			return 3
		}
	}
	slices.SortStableFunc(out, func(a, b ThreadGroupStat) int {
		return kindRank(a.Kind) - kindRank(b.Kind)
	})
	return out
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
	if target.RespectProtected && (IsProtected(target.ProtectedThreads, 0, st) || IsProtected(target.ThreadRules, 0, st)) {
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
