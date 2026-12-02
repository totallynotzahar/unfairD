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
	ProfileName     string        `json:"profile_name"`
	Scheduler       Scheduler     `json:"scheduler"`
	Priority        int           `json:"priority"`
	Nice            int           `json:"nice"`
	Affinity        topology.Role `json:"affinity"`
	CompositorBoost bool          `json:"compositor_boost"`
	WorkerMode      WorkerMode    `json:"worker_mode"`
	DebounceMS      int           `json:"debounce_ms"`
	ResyncMS        int           `json:"resync_ms"`
	Threads         []ThreadRule  `json:"threads,omitempty"`
	RestoreNative   bool          `json:"-"`
	Trace           []ReasonStep  `json:"trace"`
}

// Policy extracts the effective Policy representation of the contract.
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

// EqualTarget reports whether two contracts enforce the exact same OS-level parameters
// (including per-profile thread rules).
func (c Contract) EqualTarget(other Contract) bool {
	return c.Scheduler == other.Scheduler &&
		c.Priority == other.Priority &&
		c.Nice == other.Nice &&
		c.Affinity == other.Affinity &&
		c.CompositorBoost == other.CompositorBoost &&
		EqualThreadRules(c.Threads, other.Threads)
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

	threadsCopy := make([]ThreadRule, len(prof.Threads))
	for i := range prof.Threads {
		threadsCopy[i] = prof.Threads[i].Clone()
	}

	contract := Contract{
		ProfileName:     prof.Name,
		Scheduler:       sched,
		Priority:        prof.General.Priority,
		Nice:            prof.General.NiceValue(),
		Affinity:        affinity,
		CompositorBoost: compBoost,
		WorkerMode:      prof.WorkerMode,
		DebounceMS:      prof.DebounceMS,
		ResyncMS:        prof.ResyncMS,
		Threads:         threadsCopy,
	}
	contract.Trace = append(contract.Trace, ReasonStep{
		Stage:   "general",
		Summary: contract.Policy().String(),
		Reason:  fmt.Sprintf("profile %s general policy", prof.Name),
	})

	// Layer 2: Power Plan Override (applied only when power_profiles sensor is enabled or forced in dry-run).
	powerEnabled := true
	if cfg != nil {
		powerEnabled = cfg.Sensors.PowerProfiles.IsEnabled()
	}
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

	// Layer 4: Optional manual CLI override (explicit user intent).
	if env.ManualOverride != nil {
		before := contract.Policy().String()
		applyPolicyPatch(&contract, *env.ManualOverride)
		contract.Trace = append(contract.Trace, ReasonStep{
			Stage:   "manual_override",
			Summary: fmt.Sprintf("%s -> %s", before, contract.Policy().String()),
			Reason:  "manual CLI override",
		})
	}

	// Final invariant: compositor boost makes sense only for RT policies.
	if !contract.Scheduler.IsRT() {
		contract.CompositorBoost = false
	}

	return contract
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
			} else {
				c.Priority = 0
				c.Nice = capPolicy.NiceValue()
				c.CompositorBoost = false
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
