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
	ActiveTags      map[string]struct{}
	CompositorStack string // "wayland", "x11", or "none"
	ManualOverride  *Policy
}

// ReasonStep records one step of the Base -> Context Overrides -> Global Caps pipeline.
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

// EqualTarget reports whether two contracts enforce the exact same OS-level parameters.
func (c Contract) EqualTarget(other Contract) bool {
	return c.Scheduler == other.Scheduler &&
		c.Priority == other.Priority &&
		c.Nice == other.Nice &&
		c.Affinity == other.Affinity &&
		c.CompositorBoost == other.CompositorBoost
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

// Resolve computes the effective Contract for a matched Profile under EnvContext
// via the 3-layer pipeline: Base -> Context Overrides -> Global Caps (+ optional manual override).
func Resolve(cfg *GlobalConfig, prof *Profile, env EnvContext) Contract {
	affinity := prof.Base.Affinity
	if affinity == "" {
		affinity = topology.RoleAll
	}
	compBoost := prof.Base.Scheduler.IsRT()
	if prof.Base.CompositorBoost != nil {
		compBoost = *prof.Base.CompositorBoost
	}

	contract := Contract{
		ProfileName:     prof.Name,
		Scheduler:       prof.Base.Scheduler,
		Priority:        prof.Base.Priority,
		Nice:            prof.Base.NiceValue(),
		Affinity:        affinity,
		CompositorBoost: compBoost,
		WorkerMode:      prof.WorkerMode,
		DebounceMS:      prof.DebounceMS,
		ResyncMS:        prof.ResyncMS,
	}
	contract.Trace = append(contract.Trace, ReasonStep{
		Stage:   "base",
		Summary: contract.Policy().String(),
		Reason:  fmt.Sprintf("profile %s base policy", prof.Name),
	})

	// Layer 2: Context Overrides (sorted stably from least specific to most specific).
	var matchedOverrides []OverrideRule
	for _, ov := range prof.Overrides {
		if ov.When.Matches(env) {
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

	// Layer 3: Global Caps (strictest cap always wins; never elevates weaker policies).
	if cfg != nil {
		for _, gc := range cfg.GlobalCaps {
			if !gc.When.Matches(env) {
				continue
			}
			if len(gc.TargetTagsAny) > 0 && !profileHasAnyTag(prof, gc.TargetTagsAny) {
				continue
			}
			applyCap(&contract, gc.Cap, gc.ForceAffinity, gc.DisableCompositorBoost, "global_cap", gc.Reason)
		}
	}

	// Optional manual CLI override (explicit user intent overrides automatic caps).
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
	} else if patch.Nice != nil && !c.Scheduler.IsRT() {
		c.Nice = *patch.Nice
	}

	if patch.Affinity != "" {
		c.Affinity = patch.Affinity
	}
	if patch.CompositorBoost != nil {
		c.CompositorBoost = *patch.CompositorBoost
	}
}

func applyCap(c *Contract, capPol *Policy, forceAffinity topology.Role, disableCompBoost bool, stage, reason string) {
	before := c.Policy().String()
	changed := false

	if capPol != nil {
		curRank := c.Policy().Rank()
		capRank := capPol.Rank()
		// A cap NEVER raises a weaker policy; only lowers if current rank exceeds cap rank.
		if curRank > capRank {
			c.Scheduler = capPol.Scheduler
			if capPol.Scheduler.IsRT() {
				c.Priority = capPol.Priority
				c.Nice = 0
			} else {
				c.Priority = 0
				c.Nice = capPol.NiceValue()
				c.CompositorBoost = false
			}
			changed = true
		}
	}

	if forceAffinity != "" && c.Affinity != forceAffinity {
		// Prefer preserving "all" if already forced to all by another cap.
		if c.Affinity != topology.RoleAll || forceAffinity == topology.RoleAll {
			c.Affinity = forceAffinity
			changed = true
		}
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

func profileHasAnyTag(prof *Profile, tags []string) bool {
	for _, want := range tags {
		for _, have := range prof.Tags {
			if strings.EqualFold(want, have) {
				return true
			}
		}
	}
	return false
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}
