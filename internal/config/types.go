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

	// RecommendedMaxAppRT is the upper bound of the recommended RT priority range (1..40)
	// for user applications. Higher values (up to 99) are allowed, but emit WarnRTAboveRecommended
	// because Linux IRQ/driver kernel threads start at FIFO 50 and higher numbers do not add CPU speed.
	RecommendedMaxAppRT = 40

	// DefaultCompositorStep is the default priority steps above max(RT) for the primary
	// graphical compositor (kwin_wayland / Xorg).
	DefaultCompositorStep = 2

	// DefaultCompositorXWaylandStep is the default priority steps above max(RT) for
	// Xwayland / kwin_x11 (strictly lower than DefaultCompositorStep so Xwayland never overtakes Wayland).
	DefaultCompositorXWaylandStep = 1

	// DefaultCompositorMaxPrio is the default RT priority ceiling for the compositor stack.
	DefaultCompositorMaxPrio = 45

	// MaxSafeCompPrio is the hard upper bound for compositor.max_priority (< 50, strictly below IRQ FIFO 50).
	MaxSafeCompPrio = 49
)

// Warning codes emitted during configuration loading, validation, and manual overrides.
// Structured for CLI logs, dry-run/profile inspection, and future GUI banners.
const (
	WarnInvalidValueFallback      = "invalid_value_fallback"
	WarnRTAboveRecommended        = "rt_above_recommended"
	WarnCompositorCeilingExceeded = "compositor_ceiling_exceeded"
	WarnProfileNotFound           = "profile_not_found"
	WarnUserProfileInvalid        = "user_profile_invalid"
	WarnDeprecatedField           = "deprecated_field"
	WarnGamemodeDetected          = "gamemoded_detected"
)

// ProcessWarning represents a structured runtime warning attached to a specific process
// (e.g. a conflicting external wrapper such as gamemoderun/libgamemodeauto).
// Exposed via daemon logs, IPC status/inspect JSON, dry-run, and terminal dashboards.
type ProcessWarning struct {
	Code    string `json:"code"`
	Source  string `json:"source,omitempty"`
	Message string `json:"message"`
}

// String formats the process warning concisely for CLI and log output.
func (w ProcessWarning) String() string {
	if w.Source != "" {
		return fmt.Sprintf("[%s] %s (%s)", w.Code, w.Message, w.Source)
	}
	return fmt.Sprintf("[%s] %s", w.Code, w.Message)
}

// ConfigWarning represents a non-fatal configuration diagnostic, fallback notice, or safety warning.
type ConfigWarning struct {
	Code     string `json:"code"`
	Scope    string `json:"scope"`
	Field    string `json:"field,omitempty"`
	RawValue string `json:"raw_value,omitempty"`
	Fallback string `json:"fallback,omitempty"`
	Message  string `json:"message"`
}

// String formats the warning concisely for CLI and log output.
func (w ConfigWarning) String() string {
	loc := w.Scope
	if w.Field != "" {
		if loc != "" {
			loc += "." + w.Field
		} else {
			loc = w.Field
		}
	}
	if loc != "" {
		return fmt.Sprintf("[%s] %s: %s", w.Code, loc, w.Message)
	}
	return fmt.Sprintf("[%s] %s", w.Code, w.Message)
}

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

// String returns a readable representation of RTTimeLimit.
func (l RTTimeLimit) String() string {
	if l.IsInfinity() {
		return "infinity"
	}
	return (time.Duration(l.Microseconds) * time.Microsecond).String()
}

// ParseRTTimeLimit parses an RTTimeLimit from a Go value decoded from HJSON/JSON.
func ParseRTTimeLimit(v any) (RTTimeLimit, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return RTTimeLimit{}, err
	}
	var out RTTimeLimit
	if err := out.UnmarshalJSON(raw); err != nil {
		return RTTimeLimit{}, err
	}
	return out, nil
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

// Policy describes target CPU scheduling parameters (or a partial patch in power_plans/overrides).
type Policy struct {
	Scheduler       Scheduler     `json:"scheduler,omitempty"`
	Priority        int           `json:"priority,omitempty"`
	Nice            *int          `json:"nice,omitempty"`
	Affinity        topology.Role `json:"affinity,omitempty"`
	CompositorBoost *bool         `json:"compositor_boost,omitempty"`
}

// Clone returns a deep copy of Policy.
func (p Policy) Clone() Policy {
	cp := p
	if p.Nice != nil {
		v := *p.Nice
		cp.Nice = &v
	}
	if p.CompositorBoost != nil {
		v := *p.CompositorBoost
		cp.CompositorBoost = &v
	}
	return cp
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

// ThreadCategory classifies a per-profile thread rule for engine semantics and GUI grouping.
type ThreadCategory string

const (
	// ThreadCategoryNative matches threads already elevated/classified by the application itself
	// (e.g. PipeWire FF 83, BASS Audio RR 2, Mesa shader compiler BATCH).
	// Default action is "protect"; if overridden by the user ("apply" or "inherit"),
	// enforcer snapshots original native state and restores it on revert/shutdown.
	ThreadCategoryNative ThreadCategory = "native"

	// ThreadCategoryCustom matches named threads (reserved for v1.5/v2 comm_regex thread_rules).
	ThreadCategoryCustom ThreadCategory = "custom"
)

// ThreadAction controls how enforcer handles a thread matching a ThreadRule.
type ThreadAction string

const (
	// ThreadActionProtect skips the thread completely so its native scheduling is preserved.
	ThreadActionProtect ThreadAction = "protect"
	// ThreadActionInherit lets the profile's regular resolved policy apply to the thread.
	ThreadActionInherit ThreadAction = "inherit"
	// ThreadActionApply enforces ThreadRule.Policy on the matching thread.
	ThreadActionApply ThreadAction = "apply"
)

// ThreadMatch defines matching criteria for a per-profile ThreadRule using logical AND
// across all specified fields.
type ThreadMatch struct {
	Scheduler   Scheduler `json:"scheduler,omitempty"`
	Priority    *int      `json:"priority,omitempty"`
	MinPriority *int      `json:"min_priority,omitempty"`
	Nice        *int      `json:"nice,omitempty"`
	CommRegex   string    `json:"comm_regex,omitempty"`
	MainThread  *bool     `json:"main_thread,omitempty"`

	commRe *regexp.Regexp
}

// IsEmpty reports whether no selector criteria are configured on this ThreadMatch.
func (m ThreadMatch) IsEmpty() bool {
	return m.Scheduler == "" &&
		m.Priority == nil &&
		m.MinPriority == nil &&
		m.Nice == nil &&
		m.CommRegex == "" &&
		m.MainThread == nil
}

// HasSelector reports whether at least one positive selector (scheduler, comm_regex, or main_thread) is set.
func (m ThreadMatch) HasSelector() bool {
	return m.Scheduler != "" || m.CommRegex != "" || m.MainThread != nil
}

// Clone returns a deep copy of ThreadMatch.
func (m ThreadMatch) Clone() ThreadMatch {
	cp := m
	if m.Priority != nil {
		v := *m.Priority
		cp.Priority = &v
	}
	if m.MinPriority != nil {
		v := *m.MinPriority
		cp.MinPriority = &v
	}
	if m.Nice != nil {
		v := *m.Nice
		cp.Nice = &v
	}
	if m.MainThread != nil {
		v := *m.MainThread
		cp.MainThread = &v
	}
	return cp
}

// Equal reports whether two ThreadMatch values have identical criteria.
func (m ThreadMatch) Equal(other ThreadMatch) bool {
	return m.Scheduler == other.Scheduler &&
		m.CommRegex == other.CommRegex &&
		equalIntPtr(m.Priority, other.Priority) &&
		equalIntPtr(m.MinPriority, other.MinPriority) &&
		equalIntPtr(m.Nice, other.Nice) &&
		equalBoolPtr(m.MainThread, other.MainThread)
}

// Compile compiles CommRegex if set.
func (m *ThreadMatch) Compile() error {
	if m.CommRegex == "" {
		m.commRe = nil
		return nil
	}
	re, err := regexp.Compile(m.CommRegex)
	if err != nil {
		return fmt.Errorf("comm_regex: %w", err)
	}
	m.commRe = re
	return nil
}

// MatchesComm checks CommRegex against a thread's comm name (true if CommRegex is empty).
func (m ThreadMatch) MatchesComm(comm string) bool {
	if m.commRe == nil {
		return true
	}
	return m.commRe.MatchString(comm)
}

// ThreadRule is a per-profile rule used in both `protected_threads` (native app-accelerated
// threads, defaulting to action: "protect") and `thread_rules` (custom tuned thread groups,
// defaulting to action: "apply" with their own `general` + `power_plans` hierarchy).
type ThreadRule struct {
	Name       string           `json:"name,omitempty"`
	Category   ThreadCategory   `json:"category,omitempty"`
	Label      string           `json:"label,omitempty"`
	Enabled    *bool            `json:"enabled,omitempty"`
	Match      ThreadMatch      `json:"match,omitempty"`
	MatchAny   []ThreadMatch    `json:"match_any,omitempty"`
	Action     ThreadAction     `json:"action,omitempty"`
	General    *Policy          `json:"general,omitempty"`
	PowerPlans PowerPlansConfig `json:"power_plans,omitempty"`
	Policy     *Policy          `json:"policy,omitempty"` // Effective resolved policy in Contract (or shorthand alias for General).
}

// IsEnabled reports whether this rule is active (defaults to true).
func (r ThreadRule) IsEnabled() bool {
	if r.Enabled == nil {
		return true
	}
	return *r.Enabled
}

// DisplayName returns a short human-readable identifier for CLI/UI output.
func (r ThreadRule) DisplayName() string {
	if r.Name != "" {
		return r.Name
	}
	if r.Label != "" {
		return r.Label
	}
	return "unnamed"
}

// Matchers returns the effective OR-list of matchers (MatchAny if non-empty, else [Match] if configured).
func (r ThreadRule) Matchers() []ThreadMatch {
	if len(r.MatchAny) > 0 {
		return r.MatchAny
	}
	if !r.Match.IsEmpty() {
		return []ThreadMatch{r.Match}
	}
	return nil
}

// Compile compiles all regexes in Match and MatchAny.
func (r *ThreadRule) Compile() error {
	if err := r.Match.Compile(); err != nil {
		return err
	}
	for i := range r.MatchAny {
		if err := r.MatchAny[i].Compile(); err != nil {
			return fmt.Errorf("match_any[%d]: %w", i, err)
		}
	}
	return nil
}

// EffectiveCategory returns the rule's category (defaults to ThreadCategoryNative).
func (r ThreadRule) EffectiveCategory() ThreadCategory {
	if r.Category == "" {
		return ThreadCategoryNative
	}
	return r.Category
}

// EffectiveGeneral returns the rule's baseline policy (General if set, else Policy shorthand).
func (r ThreadRule) EffectiveGeneral() *Policy {
	if r.General != nil {
		return r.General
	}
	return r.Policy
}

// EffectiveAction returns the rule's action.
// For native rules without policy: defaults to "protect".
// For custom rules or any rule specifying General/Policy/PowerPlans: defaults to "apply".
func (r ThreadRule) EffectiveAction() ThreadAction {
	if r.Action != "" {
		return r.Action
	}
	if r.General != nil || r.Policy != nil || !r.PowerPlans.IsEmpty() {
		return ThreadActionApply
	}
	if r.Category == ThreadCategoryCustom {
		return ThreadActionApply
	}
	return ThreadActionProtect
}

// Clone returns a deep copy of ThreadRule.
func (r ThreadRule) Clone() ThreadRule {
	cp := ThreadRule{
		Name:       r.Name,
		Category:   r.Category,
		Label:      r.Label,
		Match:      r.Match.Clone(),
		Action:     r.Action,
		PowerPlans: r.PowerPlans.Clone(),
	}
	if r.Enabled != nil {
		v := *r.Enabled
		cp.Enabled = &v
	}
	if len(r.MatchAny) > 0 {
		cp.MatchAny = make([]ThreadMatch, len(r.MatchAny))
		for i := range r.MatchAny {
			cp.MatchAny[i] = r.MatchAny[i].Clone()
		}
	}
	if r.General != nil {
		p := r.General.Clone()
		cp.General = &p
	}
	if r.Policy != nil {
		p := r.Policy.Clone()
		cp.Policy = &p
	}
	return cp
}

// EqualThreadRules reports whether two ThreadRule slices have identical semantics.
func EqualThreadRules(a, b []ThreadRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].EffectiveCategory() != b[i].EffectiveCategory() ||
			a[i].Label != b[i].Label ||
			a[i].IsEnabled() != b[i].IsEnabled() ||
			a[i].EffectiveAction() != b[i].EffectiveAction() ||
			!equalThreadMatchers(a[i].Matchers(), b[i].Matchers()) ||
			!equalPolicyPtr(a[i].General, b[i].General) ||
			!equalPowerPlans(a[i].PowerPlans, b[i].PowerPlans) ||
			!equalPolicyPtr(a[i].Policy, b[i].Policy) {
			return false
		}
	}
	return true
}

func equalThreadMatchers(a, b []ThreadMatch) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

func equalPowerPlans(a, b PowerPlansConfig) bool {
	return equalPolicyPtr(a.PowerSaver, b.PowerSaver) &&
		equalPolicyPtr(a.Balanced, b.Balanced) &&
		equalPolicyPtr(a.Performance, b.Performance)
}

func equalIntPtr(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func equalBoolPtr(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func equalPolicyPtr(a, b *Policy) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Scheduler == b.Scheduler &&
		a.Priority == b.Priority &&
		equalIntPtr(a.Nice, b.Nice) &&
		a.Affinity == b.Affinity &&
		equalBoolPtr(a.CompositorBoost, b.CompositorBoost)
}

// DefaultProtectedThreads returns the standard per-profile protected native thread rules:
//   - SCHED_FIFO >= 50 (PipeWire data-loop FF 83/88, JACK, high-prio audio/IRQ)
//   - SCHED_RR >= 2 (native audio/engine threads like osu! Audio RR 2 and rtkit RR 20)
//   - SCHED_BATCH (shader disk cache, trace, disk I/O workers)
//
// All default to action: "protect". Users can override any rule's action/policy in their
// user profile; enforcer snapshots modified native threads so they restore cleanly on exit.
func DefaultProtectedThreads() []ThreadRule {
	minFIFO := 50
	minRR := 2
	return []ThreadRule{
		{
			Name:     "rt_audio_fifo",
			Category: ThreadCategoryNative,
			Label:    "PipeWire / JACK / high-prio RT audio",
			Match:    ThreadMatch{Scheduler: SchedFIFO, MinPriority: &minFIFO},
			Action:   ThreadActionProtect,
		},
		{
			Name:     "rt_audio_rr",
			Category: ThreadCategoryNative,
			Label:    "Native RR audio / rtkit threads",
			Match:    ThreadMatch{Scheduler: SchedRR, MinPriority: &minRR},
			Action:   ThreadActionProtect,
		},
		{
			Name:     "batch_workers",
			Category: ThreadCategoryNative,
			Label:    "Shader disk cache / disk I/O workers",
			Match:    ThreadMatch{Scheduler: SchedBatch},
			Action:   ThreadActionProtect,
		},
	}
}

// DefaultNativeThreads is an alias for DefaultProtectedThreads.
func DefaultNativeThreads() []ThreadRule {
	return DefaultProtectedThreads()
}

// PowerPlansConfig holds per-power-plan policy overrides layered on top of Profile.General.
// Only fields explicitly set in a plan override General; omitted fields inherit from General.
type PowerPlansConfig struct {
	PowerSaver  *Policy `json:"power-saver,omitempty"`
	Balanced    *Policy `json:"balanced,omitempty"`
	Performance *Policy `json:"performance,omitempty"`
}

// IsEmpty reports whether no per-power-plan overrides are configured.
func (pp PowerPlansConfig) IsEmpty() bool {
	return pp.PowerSaver == nil && pp.Balanced == nil && pp.Performance == nil
}

// ForPlan returns the Policy patch configured for plan ("power-saver", "balanced", "performance"), or nil.
func (pp PowerPlansConfig) ForPlan(plan string) *Policy {
	switch strings.ToLower(strings.TrimSpace(plan)) {
	case "power-saver":
		return pp.PowerSaver
	case "balanced":
		return pp.Balanced
	case "performance":
		return pp.Performance
	default:
		return nil
	}
}

// Clone returns a deep copy of PowerPlansConfig.
func (pp PowerPlansConfig) Clone() PowerPlansConfig {
	var cp PowerPlansConfig
	if pp.PowerSaver != nil {
		p := pp.PowerSaver.Clone()
		cp.PowerSaver = &p
	}
	if pp.Balanced != nil {
		p := pp.Balanced.Clone()
		cp.Balanced = &p
	}
	if pp.Performance != nil {
		p := pp.Performance.Clone()
		cp.Performance = &p
	}
	return cp
}

// PowerProfilesSensorConfig controls D-Bus power-profiles-daemon tracking.
type PowerProfilesSensorConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// IsEnabled reports whether power-profiles-daemon tracking is enabled (defaults to true).
// When false, profiles always resolve using their `general` policy (ignoring `power_plans`).
func (p PowerProfilesSensorConfig) IsEnabled() bool {
	if p.Enabled == nil {
		return true
	}
	return *p.Enabled
}

// SensorsConfig holds global toggles for daemon context sensors.
type SensorsConfig struct {
	PowerProfiles PowerProfilesSensorConfig `json:"power_profiles,omitempty"`
}

// CompositorConfig configures the compositor state machine ("Consumer > Producer").
// Invariant: Step (Wayland / Xorg) MUST be strictly greater than XWaylandStep (Xwayland / kwin_x11)
// so the XWayland translation layer can never sit above or equal to the Wayland compositor itself.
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

// OverrideRule adjusts or caps a profile's policy when its context condition holds
// (e.g. capping VPN nice to -10 while any "game" or "streaming" tag is active).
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

// WaylandMode controls how unfairD classifies a profile's display protocol on a Wayland stack
// when deciding whether Xwayland needs to be included in compositor boost.
type WaylandMode string

const (
	// WaylandAuto detects per-process XWayland usage dynamically via NETLINK_SOCK_DIAG.
	WaylandAuto WaylandMode = "auto"
	// WaylandYes declares the application as native Wayland (never boosts Xwayland for this profile).
	WaylandYes WaylandMode = "yes"
	// WaylandNo declares the application as X11/XWayland (always includes Xwayland when boosted).
	WaylandNo WaylandMode = "no"
)

// DisplayProtocol describes the resolved graphical session protocol of a process.
type DisplayProtocol string

const (
	DisplayUnknown  DisplayProtocol = ""
	DisplayWayland  DisplayProtocol = "wayland"
	DisplayXWayland DisplayProtocol = "xwayland"
	DisplayX11      DisplayProtocol = "x11"
)

// NormalizeWaylandMode validates and normalizes a wayland mode string ("auto", "yes", "no").
func NormalizeWaylandMode(raw string) (WaylandMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(WaylandAuto):
		return WaylandAuto, nil
	case string(WaylandYes), "true":
		return WaylandYes, nil
	case string(WaylandNo), "false":
		return WaylandNo, nil
	default:
		return "", fmt.Errorf("unknown wayland mode %q (expected auto, yes, or no)", raw)
	}
}

// ProfileRisk classifies the operational scheduling risk level of a profile
// for CLI inspection, doc generation, and future GUI views.
type ProfileRisk string

const (
	RiskLow    ProfileRisk = "low"
	RiskMedium ProfileRisk = "medium"
	RiskHigh   ProfileRisk = "high"
)

// NormalizeProfileRisk validates and normalizes a profile risk string ("low", "medium", "high").
func NormalizeProfileRisk(raw string) (ProfileRisk, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(RiskLow):
		return RiskLow, nil
	case string(RiskMedium):
		return RiskMedium, nil
	case string(RiskHigh):
		return RiskHigh, nil
	default:
		return "", fmt.Errorf("unknown profile risk %q (expected low, medium, or high)", raw)
	}
}

// ProfileMeta holds optional structured documentation metadata inside a profile,
// serving as the SSOT for `unfaird inspect`, `unfaird profile show`, doc generation, and future UI.
type ProfileMeta struct {
	Summary  string      `json:"summary,omitempty"`
	Why      string      `json:"why,omitempty"`
	TestedOn []string    `json:"tested_on,omitempty"`
	Caveats  []string    `json:"caveats,omitempty"`
	Risk     ProfileRisk `json:"risk,omitempty"`
}

// IsEmpty reports whether no metadata fields are populated.
func (m ProfileMeta) IsEmpty() bool {
	return m.Summary == "" &&
		m.Why == "" &&
		len(m.TestedOn) == 0 &&
		len(m.Caveats) == 0 &&
		m.Risk == ""
}

// Clone returns a deep copy of ProfileMeta.
func (m ProfileMeta) Clone() ProfileMeta {
	cp := m
	if len(m.TestedOn) > 0 {
		cp.TestedOn = append([]string(nil), m.TestedOn...)
	}
	if len(m.Caveats) > 0 {
		cp.Caveats = append([]string(nil), m.Caveats...)
	}
	return cp
}

// Profile is a modular application rule assembled from builtin defaults ->
// profiles/defaults/<name>.hjson -> profiles/user/<name>.hjson.
type Profile struct {
	Name             string            `json:"name"`
	Description      string            `json:"description,omitempty"`
	Meta             ProfileMeta       `json:"meta,omitempty"`
	SourceFile       string            `json:"source_file,omitempty"`
	DefaultFile      string            `json:"default_file,omitempty"`
	UserFile         string            `json:"user_file,omitempty"`
	Enabled          *bool             `json:"enabled,omitempty"`
	PriorityOrder    int               `json:"priority_order,omitempty"`
	Tags             []string          `json:"tags,omitempty"`
	WorkerMode       WorkerMode        `json:"worker_mode,omitempty"`
	DebounceMS       int               `json:"debounce_ms,omitempty"`
	ResyncMS         int               `json:"resync_ms,omitempty"`
	RTDelayMS        int               `json:"rt_delay_ms,omitempty"`
	Wayland          WaylandMode       `json:"wayland,omitempty"`
	AnanicySync      *bool             `json:"ananicy_sync,omitempty"`
	AnanicyNames     []string          `json:"ananicy_names,omitempty"`
	Match            MatchSpec         `json:"match"`
	General          Policy            `json:"general"`
	PowerPlans       PowerPlansConfig  `json:"power_plans,omitempty"`
	ThreadRules      []ThreadRule      `json:"thread_rules,omitempty"`
	ProtectedThreads []ThreadRule      `json:"protected_threads,omitempty"`
	Overrides        []OverrideRule    `json:"overrides,omitempty"`
	FieldSources     map[string]string `json:"field_sources,omitempty"`
	Warnings         []ConfigWarning   `json:"warnings,omitempty"`
}

// EffectiveWayland returns the profile's display protocol mode (defaults to WaylandAuto).
func (p *Profile) EffectiveWayland() WaylandMode {
	if p == nil || p.Wayland == "" {
		return WaylandAuto
	}
	return p.Wayland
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

// ProfileSummary describes a discovered profile across defaults/ and user/ directories.
type ProfileSummary struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	Risk        ProfileRisk `json:"risk,omitempty"`
	Enabled     bool        `json:"enabled"`
	HasDefault  bool        `json:"has_default"`
	HasUser     bool        `json:"has_user"`
	DefaultFile string      `json:"default_file,omitempty"`
	UserFile    string      `json:"user_file,omitempty"`
}

// GlobalConfig represents the root config.hjson along with all active (enabled) profiles.
type GlobalConfig struct {
	SocketPath          string           `json:"socket_path,omitempty"`
	ProfilesDefaultsDir string           `json:"profiles_defaults_dir,omitempty"`
	ProfilesUserDir     string           `json:"profiles_user_dir,omitempty"`
	EnabledProfiles     []string         `json:"enabled_profiles,omitempty"`
	LogLevel            string           `json:"log_level,omitempty"`
	RTTimeLimit         *RTTimeLimit     `json:"rt_time_limit,omitempty"`
	Sensors             SensorsConfig    `json:"sensors,omitempty"`
	Ananicy             AnanicyConfig    `json:"ananicy,omitempty"`
	Compositor          CompositorConfig `json:"compositor,omitempty"`

	ConfigPath        string           `json:"-"`
	Profiles          []*Profile       `json:"-"`
	AvailableProfiles []ProfileSummary `json:"-"`
	Warnings          []ConfigWarning  `json:"-"`
}

// RTTimeLimitUS returns the effective RLIMIT_RTTIME in microseconds (defaults to 10s).
func (c *GlobalConfig) RTTimeLimitUS() uint64 {
	if c == nil || c.RTTimeLimit == nil {
		return DefaultRTTimeLimitUS
	}
	return c.RTTimeLimit.Microseconds
}
