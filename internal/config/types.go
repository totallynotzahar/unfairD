package config

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

// Scheduler identifies a Linux scheduling policy.
type Scheduler string

const (
	SchedOther Scheduler = "OTHER"
	SchedFIFO  Scheduler = "FIFO"
	SchedRR    Scheduler = "RR"
	SchedBatch Scheduler = "BATCH"
	SchedIdle  Scheduler = "IDLE"
)

// NormalizeScheduler converts aliases (FF, TS, NICE, B, SCHED_*) into canonical Scheduler values.
func NormalizeScheduler(raw string) (Scheduler, error) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "", "OTHER", "SCHED_OTHER", "TS", "NICE":
		return SchedOther, nil
	case "FIFO", "FF", "SCHED_FIFO":
		return SchedFIFO, nil
	case "RR", "SCHED_RR":
		return SchedRR, nil
	case "BATCH", "B", "SCHED_BATCH":
		return SchedBatch, nil
	case "IDLE", "SCHED_IDLE":
		return SchedIdle, nil
	default:
		return "", fmt.Errorf("unknown scheduler %q", raw)
	}
}

// IsRT reports whether the scheduler belongs to the Linux real-time class.
func (s Scheduler) IsRT() bool {
	return s == SchedFIFO || s == SchedRR
}

// WorkerMode controls how a worker maintains threads for a matched process.
type WorkerMode string

const (
	WorkerOneshot WorkerMode = "oneshot"
	WorkerRolling WorkerMode = "rolling"
)

// Policy describes target CPU scheduling parameters.
type Policy struct {
	Scheduler       Scheduler     `json:"scheduler,omitempty"`
	Priority        int           `json:"priority,omitempty"`
	Nice            *int          `json:"nice,omitempty"`
	Affinity        topology.Role `json:"affinity,omitempty"`
	CompositorBoost *bool         `json:"compositor_boost,omitempty"`
}

// NiceValue returns the configured nice value or 0 if omitted.
func (p Policy) NiceValue() int {
	if p.Nice == nil {
		return 0
	}
	return *p.Nice
}

// Rank returns a total ordering value for scheduling aggressiveness, matching Linux kernel
// precedence: IDLE < BATCH(+19..-20) < OTHER(+19..-20) < RR(1..99) < FIFO(1..99) per priority.
func (p Policy) Rank() int {
	switch p.Scheduler {
	case SchedIdle:
		return 0
	case SchedBatch:
		return 100 + (20 - p.NiceValue())
	case SchedOther, "":
		return 200 + (20 - p.NiceValue())
	case SchedRR:
		return 1000 + p.Priority*2
	case SchedFIFO:
		return 1000 + p.Priority*2 + 1
	default:
		return 0
	}
}

// String returns a concise human-readable representation of the scheduling policy.
func (p Policy) String() string {
	sched := p.Scheduler
	if sched == "" {
		sched = SchedOther
	}
	var b strings.Builder
	b.WriteString(string(sched))
	if sched.IsRT() {
		fmt.Fprintf(&b, " prio=%d", p.Priority)
	} else if sched == SchedOther || sched == SchedBatch {
		fmt.Fprintf(&b, " nice=%d", p.NiceValue())
	}
	if p.Affinity != "" {
		fmt.Fprintf(&b, " affinity=%s", p.Affinity)
	}
	return b.String()
}

// ProtectedThreadRule describes native threads skipped by regular workers.
// NOTE: ProtectedThreadRule applies ONLY to regular workers, never to compositor/manager.
type ProtectedThreadRule struct {
	Scheduler Scheduler `json:"scheduler"`
	Priority  *int      `json:"priority,omitempty"`
	Nice      *int      `json:"nice,omitempty"`
}

// CompositorConfig configures the compositor state machine.
type CompositorConfig struct {
	Enabled      *bool     `json:"enabled,omitempty"`
	Scheduler    Scheduler `json:"scheduler,omitempty"`
	Step         int       `json:"step,omitempty"`
	XWaylandStep int       `json:"xwayland_step,omitempty"`
	MaxPriority  int       `json:"max_priority,omitempty"`
}

// IsEnabled returns whether compositor boosting is enabled (defaults to true).
func (c CompositorConfig) IsEnabled() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// Condition matches environment context using logical AND across all specified fields.
type Condition struct {
	PowerProfile   []string `json:"power_profile,omitempty"`
	ActiveTagsAny  []string `json:"active_tags_any,omitempty"`
	ActiveTagsAll  []string `json:"active_tags_all,omitempty"`
	ActiveTagsNone []string `json:"active_tags_none,omitempty"`
	Compositor     []string `json:"compositor,omitempty"`
}

// GlobalCap enforces an upper bound on scheduling policy and/or affinity in matching contexts.
type GlobalCap struct {
	When                   Condition     `json:"when"`
	TargetTagsAny          []string      `json:"target_tags_any,omitempty"`
	Cap                    *Policy       `json:"cap,omitempty"`
	ForceAffinity          topology.Role `json:"force_affinity,omitempty"`
	DisableCompositorBoost bool          `json:"disable_compositor_boost,omitempty"`
	Reason                 string        `json:"reason,omitempty"`
}

// OverrideRule adjusts or caps a profile's policy when its context condition holds.
type OverrideRule struct {
	When          Condition     `json:"when"`
	Policy        *Policy       `json:"policy,omitempty"`
	Cap           *Policy       `json:"cap,omitempty"`
	ForceAffinity topology.Role `json:"force_affinity,omitempty"`
	Reason        string        `json:"reason,omitempty"`
}

// MatchSpec matches a process using logical AND across all specified regex fields.
type MatchSpec struct {
	CommRegex           string `json:"comm_regex,omitempty"`
	ExeRegex            string `json:"exe_regex,omitempty"`
	CmdlineRegex        string `json:"cmdline_regex,omitempty"`
	ExcludeCmdlineRegex string `json:"exclude_cmdline_regex,omitempty"`

	commRe    *regexp.Regexp
	exeRe     *regexp.Regexp
	cmdlineRe *regexp.Regexp
	excludeRe *regexp.Regexp
}

// Profile is a modular application rule loaded from profiles.d/*.hjson.
type Profile struct {
	Name          string         `json:"name"`
	SourceFile    string         `json:"-"`
	Enabled       *bool          `json:"enabled,omitempty"`
	PriorityOrder int            `json:"priority_order,omitempty"`
	Tags          []string       `json:"tags,omitempty"`
	WorkerMode    WorkerMode     `json:"worker_mode,omitempty"`
	DebounceMS    int            `json:"debounce_ms,omitempty"`
	ResyncMS      int            `json:"resync_ms,omitempty"`
	Match         MatchSpec      `json:"match"`
	Base          Policy         `json:"base"`
	Overrides     []OverrideRule `json:"overrides,omitempty"`
}

// IsEnabled reports whether the profile is active (defaults to true).
func (p *Profile) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// GlobalConfig represents the root config.hjson along with all loaded profiles.
type GlobalConfig struct {
	SocketPath       string                `json:"socket_path,omitempty"`
	ProfilesDir      string                `json:"profiles_dir,omitempty"`
	LogLevel         string                `json:"log_level,omitempty"`
	Compositor       CompositorConfig      `json:"compositor,omitempty"`
	ProtectedThreads []ProtectedThreadRule `json:"protected_threads,omitempty"`
	GlobalCaps       []GlobalCap           `json:"global_caps,omitempty"`

	ConfigPath string     `json:"-"`
	Profiles   []*Profile `json:"-"`
}

// DefaultProtectedThreads returns the standard native-thread protection whitelist.
func DefaultProtectedThreads() []ProtectedThreadRule {
	p83 := 83
	p2 := 2
	return []ProtectedThreadRule{
		{Scheduler: SchedBatch},
		{Scheduler: SchedFIFO, Priority: &p83},
		{Scheduler: SchedRR, Priority: &p2},
	}
}
