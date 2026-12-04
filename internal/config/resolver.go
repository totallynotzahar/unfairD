package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

// EnvContext is the snapshot of current system facts used to resolve contracts.
type EnvContext struct {
	PowerProfile    string
	ForcePowerPlan  bool // True when CLI explicitly overrides --power-profile in dry-run.
	ActiveTags      map[string]struct{}
	CompositorStack string // "wayland", "x11", or "none"
	ManualOverride  *Policy
}

// ReasonStep records one step of the General -> Power Plan -> Context Overrides pipeline.
type ReasonStep struct {
	Stage   string `json:"stage"`
	Summary string `json:"summary"`
	Reason  string `json:"reason,omitempty"`
}

// Contract is the resolved scheduling target issued by the dispatcher to a worker.
type Contract struct {
	ProfileName      string        `json:"profile_name"`
	Scheduler        Scheduler     `json:"scheduler"`
	Priority         int           `json:"priority"`
	Nice             int           `json:"nice"`
	Affinity         topology.Role `json:"affinity"`
	CompositorBoost  bool          `json:"compositor_boost"`
	Wayland          WaylandMode   `json:"wayland,omitempty"`
	WorkerMode       WorkerMode    `json:"worker_mode"`
	DebounceMS       int           `json:"debounce_ms"`
	ResyncMS         int           `json:"resync_ms"`
	ProtectedThreads []ThreadRule  `json:"protected_threads,omitempty"`
	ThreadRules      []ThreadRule  `json:"thread_rules,omitempty"`
	RestoreNative    bool          `json:"-"`
	Trace            []ReasonStep  `json:"trace"`
}

// Policy extracts the effective process-level Policy representation of the contract.
func (c Contract) Policy() Policy {
	var nicePtr *int
	if !c.Scheduler.IsRT() && c.Scheduler != SchedIdle {
		n := c.Nice
		nicePtr = &n
	}
	cb := c.CompositorBoost
	return Policy{
		Scheduler:       c.Scheduler,
		Priority:        c.Priority,
		Nice:            nicePtr,
		Affinity:        c.Affinity,
		CompositorBoost: &cb,
	}
}

// HasRT reports whether either the process baseline policy or any active apply rule
// in ThreadRules or ProtectedThreads targets a Real-Time scheduler (SCHED_FIFO / SCHED_RR).
func (c Contract) HasRT() bool {
	if c.Scheduler.IsRT() {
		return true
	}
	for _, r := range c.ThreadRules {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply && r.Policy != nil && r.Policy.Scheduler.IsRT() {
			return true
		}
	}
	for _, r := range c.ProtectedThreads {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply && r.Policy != nil && r.Policy.Scheduler.IsRT() {
			return true
		}
	}
	return false
}

// MaxRT returns the highest RT priority across the process baseline policy and all active
// apply rules in ThreadRules and ProtectedThreads (0 if no RT target).
func (c Contract) MaxRT() int {
	maxPrio := 0
	if c.Scheduler.IsRT() && c.Priority > maxPrio {
		maxPrio = c.Priority
	}
	for _, r := range c.ThreadRules {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply && r.Policy != nil && r.Policy.Scheduler.IsRT() {
			if r.Policy.Priority > maxPrio {
				maxPrio = r.Policy.Priority
			}
		}
	}
	for _, r := range c.ProtectedThreads {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply && r.Policy != nil && r.Policy.Scheduler.IsRT() {
			if r.Policy.Priority > maxPrio {
				maxPrio = r.Policy.Priority
			}
		}
	}
	return maxPrio
}

// MaxBoostedRT returns the highest RT priority requesting compositor_boost across the
// process baseline policy and all active apply rules in ThreadRules / ProtectedThreads.
func (c Contract) MaxBoostedRT() int {
	maxPrio := 0
	if c.Scheduler.IsRT() && c.CompositorBoost && c.Priority > maxPrio {
		maxPrio = c.Priority
	}
	checkRule := func(r ThreadRule, defaultBoost bool) {
		if !r.IsEnabled() || r.EffectiveAction() != ThreadActionApply || r.Policy == nil || !r.Policy.Scheduler.IsRT() {
			return
		}
		boost := defaultBoost
		if r.Policy.CompositorBoost != nil {
			boost = *r.Policy.CompositorBoost
		}
		if boost && r.Policy.Priority > maxPrio {
			maxPrio = r.Policy.Priority
		}
	}
	for _, r := range c.ThreadRules {
		checkRule(r, true)
	}
	for _, r := range c.ProtectedThreads {
		checkRule(r, false)
	}
	return maxPrio
}

// NeedsCompositorBoost reports whether the process baseline policy or any active apply rule
// in ThreadRules or ProtectedThreads requests compositor_boost (covering both RT policies
// and opt-in SCHED_OTHER policies where MaxBoostedRT() == 0).
func (c Contract) NeedsCompositorBoost() bool {
	if c.MaxBoostedRT() > 0 {
		return true
	}
	if c.Scheduler == SchedOther && c.CompositorBoost {
		return true
	}
	for _, r := range c.ThreadRules {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply &&
			r.Policy != nil && r.Policy.Scheduler == SchedOther &&
			r.Policy.CompositorBoost != nil && *r.Policy.CompositorBoost {
			return true
		}
	}
	for _, r := range c.ProtectedThreads {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply &&
			r.Policy != nil && r.Policy.Scheduler == SchedOther &&
			r.Policy.CompositorBoost != nil && *r.Policy.CompositorBoost {
			return true
		}
	}
	return false
}

// HasPinnedAffinity reports whether the process baseline policy or any active apply rule
// restricts CPU affinity away from RoleAll.
func (c Contract) HasPinnedAffinity() bool {
	if c.Affinity != "" && c.Affinity != topology.RoleAll {
		return true
	}
	for _, r := range c.ThreadRules {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply && r.Policy != nil &&
			r.Policy.Affinity != "" && r.Policy.Affinity != topology.RoleAll {
			return true
		}
	}
	for _, r := range c.ProtectedThreads {
		if r.IsEnabled() && r.EffectiveAction() == ThreadActionApply && r.Policy != nil &&
			r.Policy.Affinity != "" && r.Policy.Affinity != topology.RoleAll {
			return true
		}
	}
	return false
}

// EqualTarget reports whether two contracts enforce the exact same OS-level parameters
// (including per-profile protected_threads and thread_rules).
func (c Contract) EqualTarget(other Contract) bool {
	return c.Scheduler == other.Scheduler &&
		c.Priority == other.Priority &&
		c.Nice == other.Nice &&
		c.Affinity == other.Affinity &&
		c.CompositorBoost == other.CompositorBoost &&
		EqualThreadRules(c.ProtectedThreads, other.ProtectedThreads) &&
		EqualThreadRules(c.ThreadRules, other.ThreadRules)
}

// IsRTWarmup reports whether this contract is currently deferred by an rt_delay_ms warm-up window.
func (c Contract) IsRTWarmup() bool {
	for _, step := range c.Trace {
		if step.Stage == "rt_warmup" {
			return true
		}
	}
	return false
}

// Matches evaluates all specified fields of Condition with logical AND.
func (cond Condition) Matches(env EnvContext) bool {
	if len(cond.PowerProfile) > 0 && !containsFold(cond.PowerProfile, env.PowerProfile) {
		return false
	}
	if len(cond.Compositor) > 0 && !containsFold(cond.Compositor, env.CompositorStack) {
		return false
	}
	if len(cond.ActiveTagsAny) > 0 {
		found := false
		for _, tag := range cond.ActiveTagsAny {
			if _, ok := env.ActiveTags[tag]; ok {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if len(cond.ActiveTagsAll) > 0 {
		for _, tag := range cond.ActiveTagsAll {
			if _, ok := env.ActiveTags[tag]; !ok {
				return false
			}
		}
	}
	if len(cond.ActiveTagsNone) > 0 {
		for _, tag := range cond.ActiveTagsNone {
			if _, ok := env.ActiveTags[tag]; ok {
				return false
			}
		}
	}
	return true
}

// Specificity returns how many distinct condition dimensions are constrained.
// More specific overrides take precedence over more general ones.
func (cond Condition) Specificity() int {
	score := 0
	if len(cond.PowerProfile) > 0 {
		score++
	}
	if len(cond.Compositor) > 0 {
		score++
	}
	if len(cond.ActiveTagsAny) > 0 {
		score++
	}
	if len(cond.ActiveTagsAll) > 0 {
		score += len(cond.ActiveTagsAll)
	}
	if len(cond.ActiveTagsNone) > 0 {
		score++
	}
	return score
}

// Resolve computes the effective Contract for a matched Profile under EnvContext via:
//
//	General -> Power Plan Override (when sensors.power_profiles.enabled) -> Context Overrides -> Manual CLI Override
//
// Global caps have been intentionally removed (ADR): every application profile owns its
// general baseline and per-power-plan overrides directly.
func Resolve(cfg *GlobalConfig, prof *Profile, env EnvContext) Contract {
	sched := prof.General.Scheduler
	if sched == "" {
		sched = SchedOther
	}
	affinity := prof.General.Affinity
	if affinity == "" {
		affinity = topology.RoleAll
	}
	compBoost := sched.IsRT()
	if prof.General.CompositorBoost != nil {
		compBoost = *prof.General.CompositorBoost
	}

	powerEnabled := true
	if cfg != nil {
		powerEnabled = cfg.Sensors.PowerProfiles.IsEnabled()
	}

	resolvedProtected := resolveThreadRuleList(prof.ProtectedThreads, env, powerEnabled, false)
	resolvedThreadRules := resolveThreadRuleList(prof.ThreadRules, env, powerEnabled, true)

	contract := Contract{
		ProfileName:      prof.Name,
		Scheduler:        sched,
		Priority:         prof.General.Priority,
		Nice:             prof.General.NiceValue(),
		Affinity:         affinity,
		CompositorBoost:  compBoost,
		Wayland:          prof.EffectiveWayland(),
		WorkerMode:       prof.WorkerMode,
		DebounceMS:       prof.DebounceMS,
		ResyncMS:         prof.ResyncMS,
		ProtectedThreads: resolvedProtected,
		ThreadRules:      resolvedThreadRules,
	}
	contract.Trace = append(contract.Trace, ReasonStep{
		Stage:   "general",
		Summary: contract.Policy().String(),
		Reason:  fmt.Sprintf("profile %s general policy", prof.Name),
	})

	// Layer 2: Power Plan Override (applied only when power_profiles sensor is enabled or forced in dry-run).
	if powerEnabled || env.ForcePowerPlan {
		if patch := prof.PowerPlans.ForPlan(env.PowerProfile); patch != nil {
			before := contract.Policy().String()
			applyPolicyPatch(&contract, *patch)
			contract.Trace = append(contract.Trace, ReasonStep{
				Stage:   "power_plan",
				Summary: fmt.Sprintf("%s -> %s", before, contract.Policy().String()),
				Reason:  fmt.Sprintf("power_plans.%s", strings.ToLower(strings.TrimSpace(env.PowerProfile))),
			})
		}
	} else {
		contract.Trace = append(contract.Trace, ReasonStep{
			Stage:   "power_plan",
			Summary: "skipped (using general)",
			Reason:  "sensors.power_profiles.enabled is false",
		})
	}

	// Record resolved thread_rules summary in trace for dry-run / inspect transparency.
	for _, r := range contract.ThreadRules {
		if r.EffectiveAction() == ThreadActionApply && r.Policy != nil {
			contract.Trace = append(contract.Trace, ReasonStep{
				Stage:   "thread_rule:" + r.DisplayName(),
				Summary: r.Policy.String(),
				Reason:  r.Label,
			})
		}
	}

	// Layer 3: Context Overrides (sorted stably from least specific to most specific).
	// When power_profiles sensor is disabled, overrides conditioned on power_profile do not match.
	evalEnv := env
	if !powerEnabled && !env.ForcePowerPlan {
		evalEnv.PowerProfile = "disabled"
	}
	var matchedOverrides []OverrideRule
	for _, ov := range prof.Overrides {
		if ov.When.Matches(evalEnv) {
			matchedOverrides = append(matchedOverrides, ov)
		}
	}
	slices.SortStableFunc(matchedOverrides, func(a, b OverrideRule) int {
		return a.When.Specificity() - b.When.Specificity()
	})

	// Apply policy overrides first, then override caps so caps always bound policy overrides.
	for _, ov := range matchedOverrides {
		if ov.Policy != nil {
			before := contract.Policy().String()
			applyPolicyPatch(&contract, *ov.Policy)
			contract.Trace = append(contract.Trace, ReasonStep{
				Stage:   "override",
				Summary: fmt.Sprintf("%s -> %s", before, contract.Policy().String()),
				Reason:  ov.Reason,
			})
		}
	}
	for _, ov := range matchedOverrides {
		if ov.Cap != nil || ov.ForceAffinity != "" {
			applyCap(&contract, ov.Cap, ov.ForceAffinity, false, "override_cap", ov.Reason)
		}
	}

	// Layer 4: Optional manual CLI override (explicit user intent overrides process & custom thread_rules).
	if env.ManualOverride != nil {
		before := contract.Policy().String()
		applyPolicyPatch(&contract, *env.ManualOverride)
		// Clear custom thread_rules apply overrides so a manual override (e.g. dropping to OTHER)
		// reliably governs all managed non-protected threads of the process.
		contract.ThreadRules = nil
		contract.Trace = append(contract.Trace, ReasonStep{
			Stage:   "manual_override",
			Summary: fmt.Sprintf("%s -> %s", before, contract.Policy().String()),
			Reason:  "manual CLI override (governs all non-protected threads)",
		})
	}

	// Final invariant: compositor boost is allowed for RT and opt-in SCHED_OTHER policies,
	// never for BATCH or IDLE background workloads.
	if !contract.Scheduler.IsRT() && contract.Scheduler != SchedOther {
		contract.CompositorBoost = false
	}

	return contract
}

// ResolveThreadRulePolicy computes the concrete Policy of a ThreadRule for env and powerEnabled.
func ResolveThreadRulePolicy(rule ThreadRule, env EnvContext, powerEnabled, defaultBoostForRT bool) Policy {
	base := Policy{
		Scheduler: SchedOther,
		Affinity:  topology.RoleAll,
	}
	if g := rule.EffectiveGeneral(); g != nil {
		base = g.Clone()
		if base.Scheduler == "" {
			base.Scheduler = SchedOther
		}
		if base.Affinity == "" {
			base.Affinity = topology.RoleAll
		}
		if base.Scheduler.IsRT() && base.CompositorBoost == nil {
			base.CompositorBoost = boolPtr(defaultBoostForRT)
		}
	}
	if powerEnabled || env.ForcePowerPlan {
		if patch := rule.PowerPlans.ForPlan(env.PowerProfile); patch != nil {
			base = mergePolicyPatch(base, *patch)
			if base.Scheduler.IsRT() && patch.CompositorBoost == nil && !defaultBoostForRT {
				base.CompositorBoost = boolPtr(false)
			}
		}
	}
	if base.Scheduler.IsRT() {
		if base.CompositorBoost == nil {
			base.CompositorBoost = boolPtr(defaultBoostForRT)
		}
	} else if base.Scheduler == SchedOther {
		if base.CompositorBoost == nil {
			base.CompositorBoost = boolPtr(false)
		}
	} else {
		base.CompositorBoost = boolPtr(false)
	}
	if base.Affinity == "" {
		base.Affinity = topology.RoleAll
	}
	return base
}

func resolveThreadRuleList(rules []ThreadRule, env EnvContext, powerEnabled, defaultBoostForRT bool) []ThreadRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]ThreadRule, 0, len(rules))
	for _, r := range rules {
		if !r.IsEnabled() {
			continue
		}
		cp := r.Clone()
		if cp.EffectiveAction() == ThreadActionApply {
			resolved := ResolveThreadRulePolicy(cp, env, powerEnabled, defaultBoostForRT)
			cp.Policy = &resolved
		}
		out = append(out, cp)
	}
	return out
}

func applyPolicyPatch(c *Contract, patch Policy) {
	if patch.Scheduler != "" {
		c.Scheduler = patch.Scheduler
		if patch.Scheduler.IsRT() {
			c.Priority = patch.Priority
			c.Nice = 0
			if patch.CompositorBoost == nil {
				c.CompositorBoost = true
			}
		} else {
			c.Priority = 0
			if patch.Nice != nil {
				c.Nice = *patch.Nice
			} else {
				c.Nice = 0
			}
			if patch.CompositorBoost == nil {
				c.CompositorBoost = false
			}
		}
	} else {
		if patch.Priority != 0 && c.Scheduler.IsRT() {
			c.Priority = patch.Priority
		}
		if patch.Nice != nil && !c.Scheduler.IsRT() {
			c.Nice = *patch.Nice
		}
	}

	if patch.Affinity != "" {
		c.Affinity = patch.Affinity
	}
	if patch.CompositorBoost != nil {
		c.CompositorBoost = *patch.CompositorBoost
	}
}

func applyCap(c *Contract, capPolicy *Policy, forceAffinity topology.Role, disableCompBoost bool, stage, reason string) {
	before := c.Policy().String()
	changed := false

	if capPolicy != nil {
		curPolicy := c.Policy()
		// A cap NEVER elevates a weaker policy; it only clamps when current rank > cap rank.
		if curPolicy.Rank() > capPolicy.Rank() {
			c.Scheduler = capPolicy.Scheduler
			if capPolicy.Scheduler.IsRT() {
				c.Priority = capPolicy.Priority
				c.Nice = 0
				if capPolicy.CompositorBoost != nil {
					c.CompositorBoost = *capPolicy.CompositorBoost
				}
			} else {
				c.Priority = 0
				c.Nice = capPolicy.NiceValue()
				if capPolicy.CompositorBoost != nil && capPolicy.Scheduler == SchedOther {
					c.CompositorBoost = *capPolicy.CompositorBoost
				} else {
					c.CompositorBoost = false
				}
			}
			changed = true
		}
	}

	if forceAffinity != "" && c.Affinity != forceAffinity {
		c.Affinity = forceAffinity
		changed = true
	}

	if disableCompBoost && c.CompositorBoost {
		c.CompositorBoost = false
		changed = true
	}

	if changed {
		c.Trace = append(c.Trace, ReasonStep{
			Stage:   stage,
			Summary: fmt.Sprintf("%s -> %s", before, c.Policy().String()),
			Reason:  reason,
		})
	}
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}
