package config

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

const (
	// DefaultRTTimeLimitUS is the default per-process RLIMIT_RTTIME raised before entering RT
	// (10 seconds = 10000 ms = 10_000_000 us) to prevent rtkit/PipeWire's 200ms limit from
	// killing RT workloads with SIGKILL while retaining a finite kernel runaway safeguard.
	DefaultRTTimeLimitUS uint64 = 10_000_000

	// RTTimeLimitInfinity maps to Linux RLIM_INFINITY (^uint64(0)).
	RTTimeLimitInfinity uint64 = ^uint64(0)
)

// RTTimeLimit configures the RLIMIT_RTTIME value (in microseconds) enforced before
// promoting a managed process to SCHED_FIFO or SCHED_RR.
// Accepts in HJSON/JSON:
//   - duration string ("10s", "5000ms")
//   - integer milliseconds (10000)
//   - 0 or "infinity" / "unlimited" / "inf" -> RLIM_INFINITY
type RTTimeLimit struct {
	Microseconds uint64
}

// IsInfinity reports whether the limit is RLIM_INFINITY.
func (l RTTimeLimit) IsInfinity() bool {
	return l.Microseconds == RTTimeLimitInfinity
}

// UnmarshalJSON parses a duration string, millisecond number, or 0/"infinity".
func (l *RTTimeLimit) UnmarshalJSON(data []byte) error {
	raw := strings.TrimSpace(string(data))
	if raw == "" || raw == "null" {
		l.Microseconds = DefaultRTTimeLimitUS
		return nil
	}

	// String form: "10s", "10000ms", "infinity", "0", "10000".
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("invalid rt_time_limit string: %w", err)
		}
		s = strings.TrimSpace(s)
		switch strings.ToLower(s) {
		case "", "default":
			l.Microseconds = DefaultRTTimeLimitUS
			return nil
		case "0", "inf", "infinity", "unlimited":
			l.Microseconds = RTTimeLimitInfinity
			return nil
		}
		// Plain numeric string interpreted as milliseconds.
		if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
			if ms < 0 {
				return fmt.Errorf("rt_time_limit must be >= 0, got %q", s)
			}
			if ms == 0 {
				l.Microseconds = RTTimeLimitInfinity
				return nil
			}
			l.Microseconds = uint64(ms) * 1000
			return nil
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return fmt.Errorf("invalid rt_time_limit %q (use duration like \"10s\", ms integer, or \"infinity\"): %w", s, err)
		}
		if d < 0 {
			return fmt.Errorf("rt_time_limit must be >= 0, got %q", s)
		}
		if d == 0 {
			l.Microseconds = RTTimeLimitInfinity
			return nil
		}
		us := d / time.Microsecond
		if us < 1 {
			return fmt.Errorf("rt_time_limit %q is smaller than 1us", s)
		}
		l.Microseconds = uint64(us)
		return nil
	}

	// Numeric form: integer milliseconds (0 -> RLIM_INFINITY).
	var num float64
	if err := json.Unmarshal(data, &num); err != nil {
		return fmt.Errorf("invalid rt_time_limit %s: %w", raw, err)
	}
	if num < 0 || num != float64(int64(num)) {
		return fmt.Errorf("rt_time_limit must be a non-negative integer (milliseconds), got %s", raw)
	}
	ms := int64(num)
	if ms == 0 {
		l.Microseconds = RTTimeLimitInfinity
		return nil
	}
	l.Microseconds = uint64(ms) * 1000
	return nil
}

// MarshalJSON encodes RTTimeLimit back into a human-readable value.
func (l RTTimeLimit) MarshalJSON() ([]byte, error) {
	if l.IsInfinity() {
		return json.Marshal("infinity")
	}
	return json.Marshal((time.Duration(l.Microseconds) * time.Microsecond).String())
}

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
// For RT schedulers (FIFO/RR), either exact Priority or lower-bound MinPriority may be set.
type ProtectedThreadRule struct {
	Scheduler   Scheduler `json:"scheduler"`
	Priority    *int      `json:"priority,omitempty"`
	MinPriority *int      `json:"min_priority,omitempty"`
	Nice        *int      `json:"nice,omitempty"`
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

// AnanicyConfig configures automatic ananicy-cpp no-op override synchronization
// (/etc/ananicy.d/99-unfaird-<id>.rules) so ananicy-cpp does not fight unfairD.
type AnanicyConfig struct {
	Enabled   *bool  `json:"enabled,omitempty"`
	RulesDir  string `json:"rules_dir,omitempty"`
	ReloadBin string `json:"reload_bin,omitempty"`
}

// IsEnabled reports whether automatic ananicy-cpp override syncing is enabled (defaults to true).
func (a AnanicyConfig) IsEnabled() bool {
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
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
	RTDelayMS     int            `json:"rt_delay_ms,omitempty"`
	AnanicySync   *bool          `json:"ananicy_sync,omitempty"`
	AnanicyNames  []string       `json:"ananicy_names,omitempty"`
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

// AnanicySyncEnabled reports whether unfaird should generate an ananicy-cpp override for this profile (defaults to true).
func (p *Profile) AnanicySyncEnabled() bool {
	if p.AnanicySync == nil {
		return true
	}
	return *p.AnanicySync
}

// GlobalConfig represents the root config.hjson along with all loaded profiles.
type GlobalConfig struct {
	SocketPath       string                `json:"socket_path,omitempty"`
	ProfilesDir      string                `json:"profiles_dir,omitempty"`
	LogLevel         string                `json:"log_level,omitempty"`
	RTTimeLimit      *RTTimeLimit          `json:"rt_time_limit,omitempty"`
	Ananicy          AnanicyConfig         `json:"ananicy,omitempty"`
	Compositor       CompositorConfig      `json:"compositor,omitempty"`
	ProtectedThreads []ProtectedThreadRule `json:"protected_threads,omitempty"`
	GlobalCaps       []GlobalCap           `json:"global_caps,omitempty"`

	ConfigPath string     `json:"-"`
	Profiles   []*Profile `json:"-"`
}

// RTTimeLimitUS returns the effective RLIMIT_RTTIME in microseconds (defaults to 10s).
func (c *GlobalConfig) RTTimeLimitUS() uint64 {
	if c == nil || c.RTTimeLimit == nil {
		return DefaultRTTimeLimitUS
	}
	return c.RTTimeLimit.Microseconds
}

// DefaultProtectedThreads returns the standard native-thread protection whitelist:
//   - SCHED_BATCH (shader compilers, disk I/O workers)
//   - SCHED_FIFO >= 50 (PipeWire data-loop FF 83/88, JACK, high-prio audio/IRQ)
//   - SCHED_RR >= 2 (native audio/engine threads like osu! Audio RR 2 and rtkit RR 20)
//
// Low-priority managed RT workloads (e.g. osu! FF 1, Sunshine FF 2) remain below FIFO 50
// so workers can promote and revert them cleanly, while compositor/manager bypasses this list.
func DefaultProtectedThreads() []ProtectedThreadRule {
	minFIFO := 50
	minRR := 2
	return []ProtectedThreadRule{
		{Scheduler: SchedBatch},
		{Scheduler: SchedFIFO, MinPriority: &minFIFO},
		{Scheduler: SchedRR, MinPriority: &minRR},
	}
}
