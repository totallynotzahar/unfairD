package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	hjson "github.com/hjson/hjson-go/v4"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

const (
	DefaultSocketPath          = "/run/unfaird/control.sock"
	DefaultProfilesDefaultsDir = "profiles/defaults"
	DefaultProfilesUserDir     = "profiles/user"
	DefaultLogLevel            = "info"
	DefaultDebounceMS          = 100
	DefaultResyncMS            = 1000
	DefaultAnanicyRulesDir     = "/etc/ananicy.d"
	DefaultAnanicyBin          = "ananicy-cpp"
)

// Load parses config.hjson and assembles all enabled profiles by overlaying
// profiles/defaults/<name>.hjson with profiles/user/<name>.hjson.
// Invalid individual field values gracefully fall back to their defaults with a ConfigWarning.
func Load(configPath string) (*GlobalConfig, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", configPath, err)
	}

	var rawMap map[string]any
	if err := hjson.Unmarshal(raw, &rawMap); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", configPath, err)
	}
	if rawMap == nil {
		rawMap = make(map[string]any)
	}

	cfg := newDefaultGlobalConfig(configPath)
	parseGlobalConfigMap(cfg, rawMap)

	defaultsDir, userDir := cfg.resolveProfileDirs()
	defaultFiles := scanProfileDir(defaultsDir)
	userFiles := scanProfileDir(userDir)

	enabledSet := make(map[string]struct{}, len(cfg.EnabledProfiles))
	for _, name := range cfg.EnabledProfiles {
		enabledSet[name] = struct{}{}
	}

	// Build AvailableProfiles summary across defaults/ and user/ for CLI & GUI.
	allNames := collectProfileNames(defaultFiles, userFiles)
	cfg.AvailableProfiles = make([]ProfileSummary, 0, len(allNames))
	for _, name := range allNames {
		defFile := defaultFiles[name]
		usrFile := userFiles[name]
		_, isEnabled := enabledSet[name]
		desc, risk := peekProfileOverview(defFile, usrFile)
		cfg.AvailableProfiles = append(cfg.AvailableProfiles, ProfileSummary{
			Name:        name,
			Description: desc,
			Risk:        risk,
			Enabled:     isEnabled,
			HasDefault:  defFile != "",
			HasUser:     usrFile != "",
			DefaultFile: defFile,
			UserFile:    usrFile,
		})
	}

	// Load only profiles explicitly listed in enabled_profiles.
	seenEnabled := make(map[string]struct{}, len(cfg.EnabledProfiles))
	profiles := make([]*Profile, 0, len(cfg.EnabledProfiles))
	for _, rawName := range cfg.EnabledProfiles {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if _, dup := seenEnabled[name]; dup {
			continue
		}
		seenEnabled[name] = struct{}{}

		defFile := defaultFiles[name]
		usrFile := userFiles[name]
		if defFile == "" && usrFile == "" {
			cfg.Warnings = append(cfg.Warnings, ConfigWarning{
				Code:     WarnProfileNotFound,
				Scope:    "config",
				Field:    "enabled_profiles",
				RawValue: name,
				Message:  fmt.Sprintf("enabled profile %q was not found in %s or %s; skipping", name, defaultsDir, userDir),
			})
			continue
		}

		prof, profWarnings, ok := assembleProfile(cfg, name, defFile, usrFile)
		cfg.Warnings = append(cfg.Warnings, profWarnings...)
		if !ok || prof == nil {
			continue
		}
		if prof.IsEnabled() {
			profiles = append(profiles, prof)
		}
	}

	// Deterministic matching priority: higher PriorityOrder first, then lexical Name.
	slices.SortStableFunc(profiles, func(a, b *Profile) int {
		if a.PriorityOrder != b.PriorityOrder {
			return b.PriorityOrder - a.PriorityOrder
		}
		return strings.Compare(a.Name, b.Name)
	})
	cfg.Profiles = profiles

	return cfg, nil
}

// LoadProfileByName assembles a single profile by name from cfg's defaults/ and user/ directories,
// even if it is not currently listed in enabled_profiles (useful for `unfaird profile show`).
func LoadProfileByName(cfg *GlobalConfig, name string) (*Profile, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config: global config is required")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("config: profile name is required")
	}

	defaultsDir, userDir := cfg.resolveProfileDirs()
	defaultFiles := scanProfileDir(defaultsDir)
	userFiles := scanProfileDir(userDir)
	defFile := defaultFiles[name]
	usrFile := userFiles[name]
	if defFile == "" && usrFile == "" {
		return nil, fmt.Errorf("config: profile %q not found in %s or %s", name, defaultsDir, userDir)
	}

	prof, _, ok := assembleProfile(cfg, name, defFile, usrFile)
	if !ok || prof == nil {
		return nil, fmt.Errorf("config: failed to assemble profile %q (invalid match or syntax)", name)
	}
	return prof, nil
}

// LoadProfileFile parses and validates a single standalone *.hjson profile file
// (useful in unit tests and standalone tooling).
func LoadProfileFile(path string) (*Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read profile %s: %w", path, err)
	}
	var m map[string]any
	if err := hjson.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("config: parse profile %s: %w", path, err)
	}
	stem := profileStem(path)
	if n, ok := m["name"].(string); ok && strings.TrimSpace(n) != "" {
		stem = strings.TrimSpace(n)
	}
	cfg := newDefaultGlobalConfig("")
	prof, _, ok := assembleProfile(cfg, stem, path, "")
	if !ok || prof == nil {
		return nil, fmt.Errorf("config: invalid profile %s", path)
	}
	return prof, nil
}

func newDefaultGlobalConfig(configPath string) *GlobalConfig {
	t := true
	return &GlobalConfig{
		SocketPath:          DefaultSocketPath,
		ProfilesDefaultsDir: DefaultProfilesDefaultsDir,
		ProfilesUserDir:     DefaultProfilesUserDir,
		LogLevel:            DefaultLogLevel,
		RTTimeLimit:         &RTTimeLimit{Microseconds: DefaultRTTimeLimitUS},
		Sensors: SensorsConfig{
			PowerProfiles: PowerProfilesSensorConfig{Enabled: &t},
		},
		Ananicy: AnanicyConfig{
			Enabled:   boolPtr(true),
			RulesDir:  DefaultAnanicyRulesDir,
			ReloadBin: DefaultAnanicyBin,
		},
		Compositor: CompositorConfig{
			Enabled:      boolPtr(true),
			Scheduler:    SchedRR,
			Step:         DefaultCompositorStep,
			XWaylandStep: DefaultCompositorXWaylandStep,
			MaxPriority:  DefaultCompositorMaxPrio,
		},
		ConfigPath: configPath,
	}
}

func (c *GlobalConfig) resolveProfileDirs() (string, string) {
	baseDir := ""
	if c.ConfigPath != "" {
		baseDir = filepath.Dir(c.ConfigPath)
	}
	defDir := c.ProfilesDefaultsDir
	if defDir == "" {
		defDir = DefaultProfilesDefaultsDir
	}
	if !filepath.IsAbs(defDir) && baseDir != "" {
		defDir = filepath.Join(baseDir, defDir)
	}
	usrDir := c.ProfilesUserDir
	if usrDir == "" {
		usrDir = DefaultProfilesUserDir
	}
	if !filepath.IsAbs(usrDir) && baseDir != "" {
		usrDir = filepath.Join(baseDir, usrDir)
	}
	return defDir, usrDir
}

func parseGlobalConfigMap(cfg *GlobalConfig, m map[string]any) {
	warnFallback := func(field string, raw any, fallback, msg string) {
		cfg.Warnings = append(cfg.Warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    "config",
			Field:    field,
			RawValue: fmt.Sprintf("%v", raw),
			Fallback: fallback,
			Message:  msg,
		})
	}

	if v, ok := m["socket_path"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			cfg.SocketPath = strings.TrimSpace(s)
		} else {
			warnFallback("socket_path", v, cfg.SocketPath, fmt.Sprintf("invalid socket_path %v; falling back to %q", v, cfg.SocketPath))
		}
	}

	if v, ok := m["profiles_defaults_dir"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			cfg.ProfilesDefaultsDir = strings.TrimSpace(s)
		} else {
			warnFallback("profiles_defaults_dir", v, cfg.ProfilesDefaultsDir, fmt.Sprintf("invalid profiles_defaults_dir %v; falling back to %q", v, cfg.ProfilesDefaultsDir))
		}
	}

	if v, ok := m["profiles_user_dir"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			cfg.ProfilesUserDir = strings.TrimSpace(s)
		} else {
			warnFallback("profiles_user_dir", v, cfg.ProfilesUserDir, fmt.Sprintf("invalid profiles_user_dir %v; falling back to %q", v, cfg.ProfilesUserDir))
		}
	}

	if v, ok := m["log_level"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			lvl := strings.ToLower(strings.TrimSpace(s))
			switch lvl {
			case "debug", "info", "warn", "error":
				cfg.LogLevel = lvl
			default:
				warnFallback("log_level", v, cfg.LogLevel, fmt.Sprintf("invalid log_level %q (expected debug|info|warn|error); falling back to %q", s, cfg.LogLevel))
			}
		} else {
			warnFallback("log_level", v, cfg.LogLevel, fmt.Sprintf("invalid log_level %v; falling back to %q", v, cfg.LogLevel))
		}
	}

	if v, ok := m["rt_time_limit"]; ok && !isDefaultSentinel(v) {
		lim, err := ParseRTTimeLimit(v)
		if err != nil {
			warnFallback("rt_time_limit", v, cfg.RTTimeLimit.String(), fmt.Sprintf("%v; falling back to %s", err, cfg.RTTimeLimit.String()))
		} else {
			cfg.RTTimeLimit = &lim
		}
	}

	if v, ok := m["enabled_profiles"]; ok && !isDefaultSentinel(v) {
		list, err := asStringSlice(v)
		if err != nil {
			warnFallback("enabled_profiles", v, "[]", fmt.Sprintf("invalid enabled_profiles: %v; falling back to empty list", err))
		} else {
			cfg.EnabledProfiles = list
		}
	}

	// Sensors section.
	if v, ok := m["sensors"]; ok && !isDefaultSentinel(v) {
		if sm, ok := v.(map[string]any); ok {
			if ppv, ok := sm["power_profiles"]; ok && !isDefaultSentinel(ppv) {
				if ppm, ok := ppv.(map[string]any); ok {
					if ev, ok := ppm["enabled"]; ok && !isDefaultSentinel(ev) {
						if b, ok := ev.(bool); ok {
							cfg.Sensors.PowerProfiles.Enabled = boolPtr(b)
						} else {
							warnFallback("sensors.power_profiles.enabled", ev, "true", fmt.Sprintf("invalid boolean %v; falling back to true", ev))
						}
					}
				} else {
					warnFallback("sensors.power_profiles", ppv, "enabled=true", "expected object for sensors.power_profiles; falling back to defaults")
				}
			}
		} else {
			warnFallback("sensors", v, "power_profiles.enabled=true", "expected object for sensors; falling back to defaults")
		}
	}

	// Ananicy section.
	if v, ok := m["ananicy"]; ok && !isDefaultSentinel(v) {
		if am, ok := v.(map[string]any); ok {
			if ev, ok := am["enabled"]; ok && !isDefaultSentinel(ev) {
				if b, ok := ev.(bool); ok {
					cfg.Ananicy.Enabled = boolPtr(b)
				} else {
					warnFallback("ananicy.enabled", ev, "true", fmt.Sprintf("invalid boolean %v; falling back to true", ev))
				}
			}
			if rv, ok := am["rules_dir"]; ok && !isDefaultSentinel(rv) {
				if s, ok := rv.(string); ok && strings.TrimSpace(s) != "" {
					cfg.Ananicy.RulesDir = strings.TrimSpace(s)
				} else {
					warnFallback("ananicy.rules_dir", rv, cfg.Ananicy.RulesDir, fmt.Sprintf("invalid rules_dir %v; falling back to %q", rv, cfg.Ananicy.RulesDir))
				}
			}
			if bv, ok := am["reload_bin"]; ok && !isDefaultSentinel(bv) {
				if s, ok := bv.(string); ok && strings.TrimSpace(s) != "" {
					cfg.Ananicy.ReloadBin = strings.TrimSpace(s)
				} else {
					warnFallback("ananicy.reload_bin", bv, cfg.Ananicy.ReloadBin, fmt.Sprintf("invalid reload_bin %v; falling back to %q", bv, cfg.Ananicy.ReloadBin))
				}
			}
		} else {
			warnFallback("ananicy", v, "defaults", "expected object for ananicy; falling back to defaults")
		}
	}

	// Compositor section (hard ceiling < 50 and invariant step > xwayland_step).
	if v, ok := m["compositor"]; ok && !isDefaultSentinel(v) {
		if cm, ok := v.(map[string]any); ok {
			if ev, ok := cm["enabled"]; ok && !isDefaultSentinel(ev) {
				if b, ok := ev.(bool); ok {
					cfg.Compositor.Enabled = boolPtr(b)
				} else {
					warnFallback("compositor.enabled", ev, "true", fmt.Sprintf("invalid boolean %v; falling back to true", ev))
				}
			}
			if sv, ok := cm["scheduler"]; ok && !isDefaultSentinel(sv) {
				if s, ok := sv.(string); ok {
					norm, err := NormalizeScheduler(s)
					if err == nil && norm.IsRT() {
						cfg.Compositor.Scheduler = norm
					} else {
						warnFallback("compositor.scheduler", sv, string(cfg.Compositor.Scheduler), fmt.Sprintf("compositor.scheduler must be RR or FIFO, got %q; falling back to %s", s, cfg.Compositor.Scheduler))
					}
				} else {
					warnFallback("compositor.scheduler", sv, string(cfg.Compositor.Scheduler), fmt.Sprintf("invalid compositor.scheduler %v; falling back to %s", sv, cfg.Compositor.Scheduler))
				}
			}
			if stv, ok := cm["step"]; ok && !isDefaultSentinel(stv) {
				if n, ok := asInt(stv); ok && n >= 1 {
					cfg.Compositor.Step = n
				} else {
					warnFallback("compositor.step", stv, fmt.Sprintf("%d", cfg.Compositor.Step), fmt.Sprintf("compositor.step must be integer >= 1, got %v; falling back to %d", stv, cfg.Compositor.Step))
				}
			}
			if xwv, ok := cm["xwayland_step"]; ok && !isDefaultSentinel(xwv) {
				if n, ok := asInt(xwv); ok && n >= 1 {
					cfg.Compositor.XWaylandStep = n
				} else {
					warnFallback("compositor.xwayland_step", xwv, fmt.Sprintf("%d", cfg.Compositor.XWaylandStep), fmt.Sprintf("compositor.xwayland_step must be integer >= 1, got %v; falling back to %d", xwv, cfg.Compositor.XWaylandStep))
				}
			}
			// Hard invariant: Wayland/Xorg step MUST be strictly greater than xwayland_step
			// so the XWayland translation layer can never sit above or equal to Wayland.
			if cfg.Compositor.Step <= cfg.Compositor.XWaylandStep {
				rawPair := fmt.Sprintf("step=%d, xwayland_step=%d", cfg.Compositor.Step, cfg.Compositor.XWaylandStep)
				cfg.Compositor.Step = DefaultCompositorStep
				cfg.Compositor.XWaylandStep = DefaultCompositorXWaylandStep
				warnFallback(
					"compositor.step",
					rawPair,
					fmt.Sprintf("step=%d, xwayland_step=%d", DefaultCompositorStep, DefaultCompositorXWaylandStep),
					fmt.Sprintf("compositor.step must be strictly greater than compositor.xwayland_step (%s) so Xwayland never exceeds Wayland; falling back to step=%d, xwayland_step=%d",
						rawPair, DefaultCompositorStep, DefaultCompositorXWaylandStep),
				)
			}
			if mpv, ok := cm["max_priority"]; ok && !isDefaultSentinel(mpv) {
				if n, ok := asInt(mpv); ok && n >= 1 && n <= MaxSafeCompPrio {
					cfg.Compositor.MaxPriority = n
				} else {
					warnFallback(
						"compositor.max_priority",
						mpv,
						fmt.Sprintf("%d", DefaultCompositorMaxPrio),
						fmt.Sprintf("compositor.max_priority must be in [1..%d] (strictly below Linux IRQ FIFO 50), got %v; falling back to %d", MaxSafeCompPrio, mpv, DefaultCompositorMaxPrio),
					)
				}
			}
		} else {
			warnFallback("compositor", v, "defaults", "expected object for compositor; falling back to defaults")
		}
	}
}

func scanProfileDir(dir string) map[string]string {
	out := make(map[string]string)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if strings.HasSuffix(strings.ToLower(e.Name()), ".hjson") {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	slices.Sort(files)
	for _, f := range files {
		stem := profileStem(f)
		if stem != "" {
			out[stem] = f
		}
	}
	return out
}

func profileStem(path string) string {
	base := filepath.Base(path)
	ext := filepath.Ext(base)
	return strings.TrimSpace(strings.TrimSuffix(base, ext))
}

func collectProfileNames(a, b map[string]string) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	for k := range a {
		seen[k] = struct{}{}
	}
	for k := range b {
		seen[k] = struct{}{}
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	slices.Sort(names)
	return names
}

func peekProfileOverview(defFile, usrFile string) (string, ProfileRisk) {
	desc := ""
	metaSummary := ""
	var risk ProfileRisk
	for _, f := range []string{defFile, usrFile} {
		if f == "" {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var m map[string]any
		if err := hjson.Unmarshal(raw, &m); err != nil {
			continue
		}
		if v, ok := m["description"]; ok && !isDefaultSentinel(v) {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				desc = strings.TrimSpace(s)
			}
		}
		if mv, ok := m["meta"]; ok && !isDefaultSentinel(mv) {
			if mm, ok := mv.(map[string]any); ok {
				if sv, ok := mm["summary"]; ok && !isDefaultSentinel(sv) {
					if s, ok := sv.(string); ok && strings.TrimSpace(s) != "" {
						metaSummary = strings.TrimSpace(s)
					}
				}
				if rv, ok := mm["risk"]; ok && !isDefaultSentinel(rv) {
					if s, ok := rv.(string); ok {
						if norm, err := NormalizeProfileRisk(s); err == nil {
							risk = norm
						}
					}
				}
			}
		}
	}
	if desc == "" {
		desc = metaSummary
	}
	return desc, risk
}

func newBuiltinProfile(name string) *Profile {
	return &Profile{
		Name:          name,
		Enabled:       boolPtr(true),
		PriorityOrder: 0,
		WorkerMode:    WorkerOneshot,
		DebounceMS:       DefaultDebounceMS,
		ResyncMS:         DefaultResyncMS,
		RTDelayMS:        0,
		Wayland:          WaylandAuto,
		AnanicySync:      boolPtr(true),
		ProtectedThreads: DefaultProtectedThreads(),
		General: Policy{
			Scheduler: SchedOther,
			Nice:      intPtr(0),
			Affinity:  topology.RoleAll,
		},
		FieldSources: map[string]string{
			"enabled":           "builtin",
			"priority_order":    "builtin",
			"worker_mode":       "builtin",
			"debounce_ms":       "builtin",
			"resync_ms":         "builtin",
			"rt_delay_ms":       "builtin",
			"wayland":           "builtin",
			"ananicy_sync":      "builtin",
			"protected_threads": "builtin",
			"general":           "builtin",
		},
	}
}

func assembleProfile(cfg *GlobalConfig, name, defFile, usrFile string) (*Profile, []ConfigWarning, bool) {
	prof := newBuiltinProfile(name)
	prof.DefaultFile = defFile
	prof.UserFile = usrFile
	if usrFile != "" {
		prof.SourceFile = usrFile
	} else {
		prof.SourceFile = defFile
	}

	var warnings []ConfigWarning

	// Layer 1: defaults/<name>.hjson
	if defFile != "" {
		raw, err := os.ReadFile(defFile)
		if err != nil {
			warnings = append(warnings, ConfigWarning{
				Code:    WarnUserProfileInvalid,
				Scope:   "profile:" + name,
				Field:   "default_file",
				Message: fmt.Sprintf("failed to read default profile %s: %v", defFile, err),
			})
			if usrFile == "" {
				return nil, warnings, false
			}
		} else {
			var defMap map[string]any
			if err := hjson.Unmarshal(raw, &defMap); err != nil {
				warnings = append(warnings, ConfigWarning{
					Code:    WarnUserProfileInvalid,
					Scope:   "profile:" + name,
					Field:   "default_file",
					Message: fmt.Sprintf("failed to parse default profile %s: %v", defFile, err),
				})
				if usrFile == "" {
					return nil, warnings, false
				}
			} else if defMap != nil {
				applyProfileLayer(prof, defMap, "default", &warnings)
			}
		}
	}

	// Layer 2: user/<name>.hjson (overlay with "default" inheritance & per-field graceful fallback)
	if usrFile != "" {
		raw, err := os.ReadFile(usrFile)
		if err != nil {
			warnings = append(warnings, ConfigWarning{
				Code:    WarnUserProfileInvalid,
				Scope:   "profile:" + name,
				Field:   "user_file",
				Message: fmt.Sprintf("failed to read user profile %s: %v; using defaults if available", usrFile, err),
			})
			if defFile == "" {
				return nil, warnings, false
			}
		} else {
			var usrMap map[string]any
			if err := hjson.Unmarshal(raw, &usrMap); err != nil {
				warnings = append(warnings, ConfigWarning{
					Code:    WarnUserProfileInvalid,
					Scope:   "profile:" + name,
					Field:   "user_file",
					Message: fmt.Sprintf("syntax error in user profile %s (%v); falling back to default profile", usrFile, err),
				})
				if defFile == "" {
					return nil, warnings, false
				}
			} else if usrMap != nil {
				applyProfileLayer(prof, usrMap, "user", &warnings)
			}
		}
	}

	// Ensure match is compiled and has at least one positive matcher.
	if err := prof.Match.Compile(); err != nil {
		warnings = append(warnings, ConfigWarning{
			Code:    WarnUserProfileInvalid,
			Scope:   "profile:" + name,
			Field:   "match",
			Message: fmt.Sprintf("profile %q has invalid match rules (%v); skipping profile", name, err),
		})
		return nil, warnings, false
	}

	// Compile ThreadMatch comm_regex across protected_threads and thread_rules.
	compileThreadRuleSlice(prof.ProtectedThreads, "profile:"+name, "protected_threads", &warnings)
	compileThreadRuleSlice(prof.ThreadRules, "profile:"+name, "thread_rules", &warnings)

	// Emit the two independent RT warnings across general, power_plans, overrides, thread_rules, and protected_threads.
	rtWarns := collectProfileRTWarnings(cfg, prof)
	warnings = append(warnings, rtWarns...)

	prof.Warnings = warnings
	return prof, warnings, true
}

func compileThreadRuleSlice(rules []ThreadRule, scope, section string, warnings *[]ConfigWarning) {
	for i := range rules {
		if err := rules[i].Match.Compile(); err != nil {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    fmt.Sprintf("%s[%d].match.comm_regex", section, i),
				RawValue: rules[i].Match.CommRegex,
				Fallback: "",
				Message:  fmt.Sprintf("invalid thread comm_regex (%v); clearing comm_regex on %s[%d]", err, section, i),
			})
			rules[i].Match.CommRegex = ""
			_ = rules[i].Match.Compile()
		}
		for j := range rules[i].MatchAny {
			if err := rules[i].MatchAny[j].Compile(); err != nil {
				*warnings = append(*warnings, ConfigWarning{
					Code:     WarnInvalidValueFallback,
					Scope:    scope,
					Field:    fmt.Sprintf("%s[%d].match_any[%d].comm_regex", section, i, j),
					RawValue: rules[i].MatchAny[j].CommRegex,
					Fallback: "",
					Message:  fmt.Sprintf("invalid thread comm_regex (%v); clearing comm_regex on %s[%d].match_any[%d]", err, section, i, j),
				})
				rules[i].MatchAny[j].CommRegex = ""
				_ = rules[i].MatchAny[j].Compile()
			}
		}
	}
}

func applyProfileLayer(prof *Profile, m map[string]any, source string, warnings *[]ConfigWarning) {
	scope := "profile:" + prof.Name
	addFallback := func(field string, raw any, fallback, msg string) {
		prof.FieldSources[field] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    scope,
			Field:    field,
			RawValue: fmt.Sprintf("%v", raw),
			Fallback: fallback,
			Message:  msg,
		})
	}

	if v, ok := m["description"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			prof.Description = strings.TrimSpace(s)
			prof.FieldSources["description"] = source
		} else {
			addFallback("description", v, prof.Description, fmt.Sprintf("invalid description %v; keeping %q", v, prof.Description))
		}
	}

	if v, ok := m["meta"]; ok && !isDefaultSentinel(v) {
		if mm, ok := v.(map[string]any); ok {
			applyMetaMap(&prof.Meta, mm, prof, source, warnings)
		} else {
			addFallback("meta", v, "previous meta", "expected object for meta; keeping previous meta")
		}
	}

	if v, ok := m["enabled"]; ok && !isDefaultSentinel(v) {
		if b, ok := v.(bool); ok {
			prof.Enabled = boolPtr(b)
			prof.FieldSources["enabled"] = source
		} else {
			addFallback("enabled", v, fmt.Sprintf("%v", prof.IsEnabled()), fmt.Sprintf("invalid enabled boolean %v; keeping %v", v, prof.IsEnabled()))
		}
	}

	if v, ok := m["priority_order"]; ok && !isDefaultSentinel(v) {
		if n, ok := asInt(v); ok {
			prof.PriorityOrder = n
			prof.FieldSources["priority_order"] = source
		} else {
			addFallback("priority_order", v, fmt.Sprintf("%d", prof.PriorityOrder), fmt.Sprintf("invalid priority_order %v; keeping %d", v, prof.PriorityOrder))
		}
	}

	if v, ok := m["tags"]; ok && !isDefaultSentinel(v) {
		if list, err := asStringSlice(v); err == nil {
			prof.Tags = list
			prof.FieldSources["tags"] = source
		} else {
			addFallback("tags", v, fmt.Sprintf("%v", prof.Tags), fmt.Sprintf("invalid tags (%v); keeping %v", err, prof.Tags))
		}
	}

	if v, ok := m["worker_mode"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			wm := WorkerMode(strings.ToLower(strings.TrimSpace(s)))
			if wm == WorkerOneshot || wm == WorkerRolling {
				prof.WorkerMode = wm
				prof.FieldSources["worker_mode"] = source
			} else {
				addFallback("worker_mode", v, string(prof.WorkerMode), fmt.Sprintf("worker_mode must be oneshot or rolling, got %q; keeping %q", s, prof.WorkerMode))
			}
		} else {
			addFallback("worker_mode", v, string(prof.WorkerMode), fmt.Sprintf("invalid worker_mode %v; keeping %q", v, prof.WorkerMode))
		}
	}

	if v, ok := m["debounce_ms"]; ok && !isDefaultSentinel(v) {
		if n, ok := asInt(v); ok && n >= 0 {
			prof.DebounceMS = n
			prof.FieldSources["debounce_ms"] = source
		} else {
			addFallback("debounce_ms", v, fmt.Sprintf("%d", prof.DebounceMS), fmt.Sprintf("debounce_ms must be integer >= 0, got %v; keeping %d", v, prof.DebounceMS))
		}
	}

	if v, ok := m["resync_ms"]; ok && !isDefaultSentinel(v) {
		if n, ok := asInt(v); ok && n >= 0 {
			prof.ResyncMS = n
			prof.FieldSources["resync_ms"] = source
		} else {
			addFallback("resync_ms", v, fmt.Sprintf("%d", prof.ResyncMS), fmt.Sprintf("resync_ms must be integer >= 0, got %v; keeping %d", v, prof.ResyncMS))
		}
	}

	if v, ok := m["rt_delay_ms"]; ok && !isDefaultSentinel(v) {
		if n, ok := asInt(v); ok && n >= 0 {
			prof.RTDelayMS = n
			prof.FieldSources["rt_delay_ms"] = source
		} else {
			addFallback("rt_delay_ms", v, fmt.Sprintf("%d", prof.RTDelayMS), fmt.Sprintf("rt_delay_ms must be integer >= 0, got %v; keeping %d", v, prof.RTDelayMS))
		}
	}

	if v, ok := m["wayland"]; ok && !isDefaultSentinel(v) {
		switch val := v.(type) {
		case string:
			if norm, err := NormalizeWaylandMode(val); err == nil {
				prof.Wayland = norm
				prof.FieldSources["wayland"] = source
			} else {
				addFallback("wayland", v, string(prof.EffectiveWayland()), fmt.Sprintf("%v; keeping %q", err, prof.EffectiveWayland()))
			}
		case bool:
			if val {
				prof.Wayland = WaylandYes
			} else {
				prof.Wayland = WaylandNo
			}
			prof.FieldSources["wayland"] = source
		default:
			addFallback("wayland", v, string(prof.EffectiveWayland()), fmt.Sprintf("wayland must be auto, yes, or no, got %v; keeping %q", v, prof.EffectiveWayland()))
		}
	}

	if v, ok := m["ananicy_sync"]; ok && !isDefaultSentinel(v) {
		if b, ok := v.(bool); ok {
			prof.AnanicySync = boolPtr(b)
			prof.FieldSources["ananicy_sync"] = source
		} else {
			addFallback("ananicy_sync", v, fmt.Sprintf("%v", prof.AnanicySyncEnabled()), fmt.Sprintf("invalid ananicy_sync %v; keeping %v", v, prof.AnanicySyncEnabled()))
		}
	}

	if v, ok := m["ananicy_names"]; ok && !isDefaultSentinel(v) {
		if list, err := asStringSlice(v); err == nil {
			prof.AnanicyNames = list
			prof.FieldSources["ananicy_names"] = source
		} else {
			addFallback("ananicy_names", v, fmt.Sprintf("%v", prof.AnanicyNames), fmt.Sprintf("invalid ananicy_names (%v); keeping %v", err, prof.AnanicyNames))
		}
	}

	// Match section (merged key-by-key; invalid regex falls back to baseline regex).
	if v, ok := m["match"]; ok && !isDefaultSentinel(v) {
		if mm, ok := v.(map[string]any); ok {
			applyMatchField(&prof.Match.CommRegex, mm, "comm_regex", prof, source, warnings)
			applyMatchField(&prof.Match.ExeRegex, mm, "exe_regex", prof, source, warnings)
			applyMatchField(&prof.Match.CmdlineRegex, mm, "cmdline_regex", prof, source, warnings)
			applyMatchField(&prof.Match.ExcludeCmdlineRegex, mm, "exclude_cmdline_regex", prof, source, warnings)
		} else {
			addFallback("match", v, "previous match", "expected object for match; keeping default match")
		}
	}

	// Legacy `threads` key compatibility: split native entries into protected_threads and custom into thread_rules.
	if v, ok := m["threads"]; ok && !isDefaultSentinel(v) {
		*warnings = append(*warnings, ConfigWarning{
			Code:    WarnDeprecatedField,
			Scope:   scope,
			Field:   "threads",
			Message: "field `threads` is deprecated; use `protected_threads` (native app-accelerated threads) and `thread_rules` (custom per-thread policies)",
		})
		applyLegacyThreadsField(prof, v, source, warnings)
	}

	// Per-profile protected_threads (native app-accelerated threads; default action: protect).
	if v, ok := m["protected_threads"]; ok && !isDefaultSentinel(v) {
		applyThreadRuleList(&prof.ProtectedThreads, v, "protected_threads", ThreadCategoryNative, prof, source, warnings)
	}

	// Per-profile thread_rules (custom tuned thread groups with their own general + power_plans).
	if v, ok := m["thread_rules"]; ok && !isDefaultSentinel(v) {
		applyThreadRuleList(&prof.ThreadRules, v, "thread_rules", ThreadCategoryCustom, prof, source, warnings)
	}

	// General policy (outside power_plans — default baseline for the entire profile).
	if v, ok := m["general"]; ok && !isDefaultSentinel(v) {
		if pm, ok := v.(map[string]any); ok {
			applyPolicyMap(&prof.General, pm, false, "general", prof, source, warnings)
			prof.FieldSources["general"] = source
		} else {
			addFallback("general", v, prof.General.String(), "expected object for general policy; keeping default")
		}
	}

	// PowerPlans section (overrides on top of general per power plan).
	if v, ok := m["power_plans"]; ok && !isDefaultSentinel(v) {
		if ppm, ok := v.(map[string]any); ok {
			applyPowerPlanField(&prof.PowerPlans.PowerSaver, ppm, "power-saver", prof, source, warnings)
			applyPowerPlanField(&prof.PowerPlans.Balanced, ppm, "balanced", prof, source, warnings)
			applyPowerPlanField(&prof.PowerPlans.Performance, ppm, "performance", prof, source, warnings)
		} else {
			addFallback("power_plans", v, "default power_plans", "expected object for power_plans; keeping default")
		}
	}

	// Context overrides (e.g. active_tags_any / compositor).
	if v, ok := m["overrides"]; ok && !isDefaultSentinel(v) {
		if ovs, err := parseOverrides(v, scope, warnings); err == nil {
			prof.Overrides = ovs
			prof.FieldSources["overrides"] = source
		} else {
			addFallback("overrides", v, "default overrides", fmt.Sprintf("invalid overrides (%v); keeping default overrides", err))
		}
	}
}

func applyMetaMap(dst *ProfileMeta, mm map[string]any, prof *Profile, source string, warnings *[]ConfigWarning) {
	scope := "profile:" + prof.Name
	warnField := func(sub string, raw any, fallback, msg string) {
		field := "meta." + sub
		prof.FieldSources[field] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    scope,
			Field:    field,
			RawValue: fmt.Sprintf("%v", raw),
			Fallback: fallback,
			Message:  msg,
		})
	}

	if v, ok := mm["summary"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			dst.Summary = strings.TrimSpace(s)
			prof.FieldSources["meta.summary"] = source
		} else {
			warnField("summary", v, dst.Summary, fmt.Sprintf("meta.summary must be a string, got %v; keeping %q", v, dst.Summary))
		}
	}

	if v, ok := mm["why"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			dst.Why = strings.TrimSpace(s)
			prof.FieldSources["meta.why"] = source
		} else {
			warnField("why", v, dst.Why, fmt.Sprintf("meta.why must be a string, got %v; keeping %q", v, dst.Why))
		}
	}

	if v, ok := mm["tested_on"]; ok && !isDefaultSentinel(v) {
		if list, err := asStringSlice(v); err == nil {
			dst.TestedOn = list
			prof.FieldSources["meta.tested_on"] = source
		} else {
			warnField("tested_on", v, fmt.Sprintf("%v", dst.TestedOn), fmt.Sprintf("invalid meta.tested_on (%v); keeping %v", err, dst.TestedOn))
		}
	}

	if v, ok := mm["caveats"]; ok && !isDefaultSentinel(v) {
		if list, err := asStringSlice(v); err == nil {
			dst.Caveats = list
			prof.FieldSources["meta.caveats"] = source
		} else {
			warnField("caveats", v, fmt.Sprintf("%v", dst.Caveats), fmt.Sprintf("invalid meta.caveats (%v); keeping %v", err, dst.Caveats))
		}
	}

	if v, ok := mm["risk"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			norm, err := NormalizeProfileRisk(s)
			if err == nil {
				dst.Risk = norm
				prof.FieldSources["meta.risk"] = source
			} else {
				warnField("risk", v, string(dst.Risk), fmt.Sprintf("%v; keeping %q", err, dst.Risk))
			}
		} else {
			warnField("risk", v, string(dst.Risk), fmt.Sprintf("meta.risk must be low, medium, or high, got %v; keeping %q", v, dst.Risk))
		}
	}
}

func applyMatchField(dst *string, mm map[string]any, key string, prof *Profile, source string, warnings *[]ConfigWarning) {
	v, ok := mm[key]
	if !ok || isDefaultSentinel(v) {
		return
	}
	field := "match." + key
	s, ok := v.(string)
	if !ok {
		prof.FieldSources[field] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    "profile:" + prof.Name,
			Field:    field,
			RawValue: fmt.Sprintf("%v", v),
			Fallback: *dst,
			Message:  fmt.Sprintf("%s must be a regex string, got %v; keeping %q", field, v, *dst),
		})
		return
	}
	if s != "" {
		if _, err := compileSingleRegex(s); err != nil {
			prof.FieldSources[field] = "fallback"
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    "profile:" + prof.Name,
				Field:    field,
				RawValue: s,
				Fallback: *dst,
				Message:  fmt.Sprintf("invalid regex in %s (%v); keeping %q", field, err, *dst),
			})
			return
		}
	}
	*dst = s
	prof.FieldSources[field] = source
}

func applyPowerPlanField(dst **Policy, ppm map[string]any, planKey string, prof *Profile, source string, warnings *[]ConfigWarning) {
	v, ok := ppm[planKey]
	if !ok || isDefaultSentinel(v) {
		return
	}
	prefix := "power_plans." + planKey
	pm, ok := v.(map[string]any)
	if !ok {
		prof.FieldSources[prefix] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    "profile:" + prof.Name,
			Field:    prefix,
			RawValue: fmt.Sprintf("%v", v),
			Fallback: "default",
			Message:  fmt.Sprintf("expected object or \"default\" for %s; keeping default", prefix),
		})
		return
	}
	if len(pm) == 0 {
		// Empty object means no overrides over baseline for this plan.
		return
	}
	if *dst == nil {
		*dst = &Policy{}
	}
	applyPolicyMap(*dst, pm, true, prefix, prof, source, warnings)
}

func applyPolicyMap(dst *Policy, pm map[string]any, allowPartial bool, prefix string, prof *Profile, source string, warnings *[]ConfigWarning) {
	scope := "profile:" + prof.Name
	warnField := func(sub string, raw any, fallback, msg string) {
		field := prefix + "." + sub
		prof.FieldSources[field] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    scope,
			Field:    field,
			RawValue: fmt.Sprintf("%v", raw),
			Fallback: fallback,
			Message:  msg,
		})
	}

	prevSched := dst.Scheduler

	// 1. Scheduler
	if v, ok := pm["scheduler"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			norm, err := NormalizeScheduler(s)
			if err == nil {
				dst.Scheduler = norm
				prof.FieldSources[prefix+".scheduler"] = source
				// Clear opposite-class fields when switching between RT and non-RT so stale fields from defaults don't linger.
				if prevSched != "" && prevSched.IsRT() && !norm.IsRT() {
					dst.Priority = 0
					if _, hasCB := pm["compositor_boost"]; !hasCB {
						dst.CompositorBoost = nil
					}
				} else if !prevSched.IsRT() && norm.IsRT() {
					dst.Nice = nil
				}
			} else {
				warnField("scheduler", v, string(dst.Scheduler), fmt.Sprintf("invalid scheduler %q; keeping %q", s, dst.Scheduler))
			}
		} else {
			warnField("scheduler", v, string(dst.Scheduler), fmt.Sprintf("invalid scheduler %v; keeping %q", v, dst.Scheduler))
		}
	}

	// 2. Priority (1..99 allowed for RT; no hard cap on apps)
	if v, ok := pm["priority"]; ok && !isDefaultSentinel(v) {
		if n, ok := asInt(v); ok && n >= 1 && n <= 99 {
			dst.Priority = n
			prof.FieldSources[prefix+".priority"] = source
		} else {
			warnField("priority", v, fmt.Sprintf("%d", dst.Priority), fmt.Sprintf("priority must be integer in [1..99], got %v; keeping %d", v, dst.Priority))
		}
	}

	// 3. Nice (-20..19)
	if v, ok := pm["nice"]; ok && !isDefaultSentinel(v) {
		if n, ok := asInt(v); ok && n >= -20 && n <= 19 {
			dst.Nice = intPtr(n)
			prof.FieldSources[prefix+".nice"] = source
		} else {
			warnField("nice", v, fmt.Sprintf("%d", dst.NiceValue()), fmt.Sprintf("nice must be integer in [-20..19], got %v; keeping %d", v, dst.NiceValue()))
		}
	}

	// 4. Affinity role
	if v, ok := pm["affinity"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			role := topology.Role(strings.TrimSpace(s))
			if topology.IsValidRole(role) {
				dst.Affinity = role
				prof.FieldSources[prefix+".affinity"] = source
			} else {
				warnField("affinity", v, string(dst.Affinity), fmt.Sprintf("unknown affinity role %q (valid: all, p_cores_all, p_cores_phys, e_cores); keeping %q", s, dst.Affinity))
			}
		} else {
			warnField("affinity", v, string(dst.Affinity), fmt.Sprintf("invalid affinity %v; keeping %q", v, dst.Affinity))
		}
	}

	// 5. CompositorBoost
	if v, ok := pm["compositor_boost"]; ok && !isDefaultSentinel(v) {
		if b, ok := v.(bool); ok {
			dst.CompositorBoost = boolPtr(b)
			prof.FieldSources[prefix+".compositor_boost"] = source
		} else {
			cur := false
			if dst.CompositorBoost != nil {
				cur = *dst.CompositorBoost
			}
			warnField("compositor_boost", v, fmt.Sprintf("%v", cur), fmt.Sprintf("invalid compositor_boost boolean %v; keeping %v", v, cur))
		}
	}

	// Coherence repair: if scheduler is RT but priority wasn't set or got cleared, fallback priority to 1.
	if dst.Scheduler.IsRT() && (dst.Priority < 1 || dst.Priority > 99) {
		warnField("priority", dst.Priority, "1", fmt.Sprintf("RT scheduler %s requires priority in [1..99]; falling back to 1", dst.Scheduler))
		dst.Priority = 1
	}
	if !allowPartial && dst.Scheduler == "" {
		dst.Scheduler = SchedOther
	}
	if !allowPartial && dst.Affinity == "" {
		dst.Affinity = topology.RoleAll
	}
}

func applyLegacyThreadsField(prof *Profile, v any, source string, warnings *[]ConfigWarning) {
	scope := "profile:" + prof.Name
	arr, ok := v.([]any)
	if !ok {
		prof.FieldSources["threads"] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    scope,
			Field:    "threads",
			RawValue: fmt.Sprintf("%v", v),
			Fallback: "default protected_threads",
			Message:  "invalid legacy threads list (expected array); keeping defaults",
		})
		return
	}

	var nativeItems []any
	var customItems []any
	for _, item := range arr {
		if rm, ok := item.(map[string]any); ok {
			if cat, ok := rm["category"].(string); ok && strings.EqualFold(strings.TrimSpace(cat), string(ThreadCategoryCustom)) {
				customItems = append(customItems, item)
				continue
			}
		}
		nativeItems = append(nativeItems, item)
	}
	if len(arr) == 0 {
		prof.ProtectedThreads = nil
		prof.FieldSources["protected_threads"] = source
		return
	}
	if len(nativeItems) > 0 {
		applyThreadRuleList(&prof.ProtectedThreads, nativeItems, "protected_threads", ThreadCategoryNative, prof, source, warnings)
	}
	if len(customItems) > 0 {
		applyThreadRuleList(&prof.ThreadRules, customItems, "thread_rules", ThreadCategoryCustom, prof, source, warnings)
	}
}

func applyThreadRuleList(dst *[]ThreadRule, v any, section string, defaultCat ThreadCategory, prof *Profile, source string, warnings *[]ConfigWarning) {
	scope := "profile:" + prof.Name
	arr, ok := v.([]any)
	if !ok {
		prof.FieldSources[section] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    scope,
			Field:    section,
			RawValue: fmt.Sprintf("%v", v),
			Fallback: "default " + section,
			Message:  fmt.Sprintf("invalid %s (expected array); keeping defaults", section),
		})
		return
	}

	// Explicit empty array clears the section (e.g., user wants to disable all default thread_rules).
	if len(arr) == 0 {
		*dst = nil
		prof.FieldSources[section] = source
		return
	}

	// Non-user layer ("default") defines the full baseline list cleanly.
	if source != "user" {
		out := make([]ThreadRule, 0, len(arr))
		for i, item := range arr {
			rm, ok := item.(map[string]any)
			if !ok {
				*warnings = append(*warnings, ConfigWarning{
					Code:     WarnInvalidValueFallback,
					Scope:    scope,
					Field:    fmt.Sprintf("%s[%d]", section, i),
					RawValue: fmt.Sprintf("%v", item),
					Fallback: "skipped",
					Message:  fmt.Sprintf("%s[%d] must be an object; skipping invalid entry", section, i),
				})
				continue
			}
			var rule ThreadRule
			prefix := threadRuleFieldPrefix(section, rm, i)
			if overlayThreadRule(&rule, rm, defaultCat, prof, source, prefix, true, warnings) {
				out = append(out, rule)
			}
		}
		*dst = out
		prof.FieldSources[section] = source
		return
	}

	// User overlay layer: merge matching entries by name, label, or identical match selector
	// while preserving untouched default entries, and append any new user rules.
	out := make([]ThreadRule, len(*dst))
	for i := range *dst {
		out[i] = (*dst)[i].Clone()
	}

	for i, item := range arr {
		rm, ok := item.(map[string]any)
		if !ok {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    fmt.Sprintf("%s[%d]", section, i),
				RawValue: fmt.Sprintf("%v", item),
				Fallback: "skipped",
				Message:  fmt.Sprintf("%s[%d] must be an object; skipping invalid entry", section, i),
			})
			continue
		}

		prefix := threadRuleFieldPrefix(section, rm, i)
		idx := findMatchingThreadRuleIndex(out, rm)
		if idx >= 0 {
			overlayThreadRule(&out[idx], rm, defaultCat, prof, source, prefix, false, warnings)
		} else {
			var rule ThreadRule
			if overlayThreadRule(&rule, rm, defaultCat, prof, source, prefix, true, warnings) {
				out = append(out, rule)
			}
		}
	}

	*dst = out
	prof.FieldSources[section] = source
}

func threadRuleFieldPrefix(section string, rm map[string]any, idx int) string {
	if s, ok := rm["name"].(string); ok && strings.TrimSpace(s) != "" {
		return section + "." + strings.TrimSpace(s)
	}
	return fmt.Sprintf("%s[%d]", section, idx)
}

func findMatchingThreadRuleIndex(existing []ThreadRule, rm map[string]any) int {
	// 1. Match by explicit name (case-insensitive).
	if s, ok := rm["name"].(string); ok && strings.TrimSpace(s) != "" {
		want := strings.TrimSpace(s)
		for i := range existing {
			if existing[i].Name != "" && strings.EqualFold(existing[i].Name, want) {
				return i
			}
		}
	}
	// 2. Match by explicit label (case-insensitive).
	if s, ok := rm["label"].(string); ok && strings.TrimSpace(s) != "" {
		want := strings.TrimSpace(s)
		for i := range existing {
			if existing[i].Label != "" && strings.EqualFold(existing[i].Label, want) {
				return i
			}
		}
	}
	// 3. Match by identical single match selector (helpful when overriding protected_threads without name/label).
	var dummyWarns []ConfigWarning
	if mv, ok := rm["match"].(map[string]any); ok {
		if probe, ok := parseThreadMatchMap(mv, "probe", "probe", &dummyWarns); ok && probe.HasSelector() {
			for i := range existing {
				if len(existing[i].MatchAny) == 0 && existing[i].Match.Equal(probe) {
					return i
				}
			}
		}
	}
	return -1
}

func overlayThreadRule(
	rule *ThreadRule,
	rm map[string]any,
	defaultCat ThreadCategory,
	prof *Profile,
	source string,
	prefix string,
	isNew bool,
	warnings *[]ConfigWarning,
) bool {
	scope := "profile:" + prof.Name
	if isNew {
		rule.Category = defaultCat
	}

	if v, ok := rm["name"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			rule.Name = strings.TrimSpace(s)
			prof.FieldSources[prefix+".name"] = source
		}
	}

	if v, ok := rm["category"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			cat := ThreadCategory(strings.ToLower(strings.TrimSpace(s)))
			if cat == ThreadCategoryNative || cat == ThreadCategoryCustom {
				rule.Category = cat
			} else {
				*warnings = append(*warnings, ConfigWarning{
					Code:     WarnInvalidValueFallback,
					Scope:    scope,
					Field:    prefix + ".category",
					RawValue: s,
					Fallback: string(defaultCat),
					Message:  fmt.Sprintf("unknown thread category %q (expected native|custom); falling back to %s", s, defaultCat),
				})
			}
		}
	}

	if v, ok := rm["label"]; ok && !isDefaultSentinel(v) {
		if s, ok := v.(string); ok {
			rule.Label = strings.TrimSpace(s)
			prof.FieldSources[prefix+".label"] = source
		}
	}

	if v, ok := rm["enabled"]; ok && !isDefaultSentinel(v) {
		if b, ok := v.(bool); ok {
			rule.Enabled = boolPtr(b)
			prof.FieldSources[prefix+".enabled"] = source
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".enabled",
				RawValue: fmt.Sprintf("%v", v),
				Fallback: fmt.Sprintf("%v", rule.IsEnabled()),
				Message:  fmt.Sprintf("invalid boolean for %s.enabled (%v); keeping %v", prefix, v, rule.IsEnabled()),
			})
		}
	}

	// Matchers: support match_any (array of OR matchers), match (single matcher), or flat fields.
	if mav, ok := rm["match_any"]; ok && !isDefaultSentinel(mav) {
		arr, ok := mav.([]any)
		if !ok {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".match_any",
				RawValue: fmt.Sprintf("%v", mav),
				Fallback: "previous match",
				Message:  fmt.Sprintf("%s.match_any must be an array of match objects", prefix),
			})
			if isNew {
				return false
			}
		} else {
			var parsed []ThreadMatch
			for j, elem := range arr {
				mm, ok := elem.(map[string]any)
				if !ok {
					*warnings = append(*warnings, ConfigWarning{
						Code:     WarnInvalidValueFallback,
						Scope:    scope,
						Field:    fmt.Sprintf("%s.match_any[%d]", prefix, j),
						RawValue: fmt.Sprintf("%v", elem),
						Fallback: "skipped",
						Message:  fmt.Sprintf("%s.match_any[%d] must be an object; skipping", prefix, j),
					})
					continue
				}
				if tm, ok := parseThreadMatchMap(mm, scope, fmt.Sprintf("%s.match_any[%d]", prefix, j), warnings); ok {
					parsed = append(parsed, tm)
				}
			}
			if len(parsed) > 0 {
				rule.MatchAny = parsed
				rule.Match = ThreadMatch{}
				prof.FieldSources[prefix+".match_any"] = source
			} else if isNew {
				*warnings = append(*warnings, ConfigWarning{
					Code:    WarnInvalidValueFallback,
					Scope:   scope,
					Field:   prefix + ".match_any",
					Message: fmt.Sprintf("%s.match_any has no valid matchers; skipping entry", prefix),
				})
				return false
			}
		}
	} else if mv, ok := rm["match"]; ok && !isDefaultSentinel(mv) {
		mm, ok := mv.(map[string]any)
		if !ok {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".match",
				RawValue: fmt.Sprintf("%v", mv),
				Fallback: "previous match",
				Message:  fmt.Sprintf("%s.match must be an object", prefix),
			})
			if isNew {
				return false
			}
		} else if tm, ok := parseThreadMatchMap(mm, scope, prefix+".match", warnings); ok {
			rule.Match = tm
			rule.MatchAny = nil
			prof.FieldSources[prefix+".match"] = source
		} else if isNew {
			return false
		}
	} else if isNew {
		// Support flat scheduler/comm_regex/main_thread fields for convenience on new rules.
		if tm, ok := parseThreadMatchMap(rm, scope, prefix+".match", warnings); ok {
			rule.Match = tm
			prof.FieldSources[prefix+".match"] = source
		} else {
			return false
		}
	}

	if len(rule.Matchers()) == 0 {
		*warnings = append(*warnings, ConfigWarning{
			Code:    WarnInvalidValueFallback,
			Scope:   scope,
			Field:   prefix + ".match",
			Message: fmt.Sprintf("%s must specify at least scheduler, comm_regex, or main_thread; skipping entry", prefix),
		})
		return false
	}

	// Baseline policy: supports `general` (preferred, Model 2A) as well as shorthand `policy`.
	policyProvided := false
	for _, key := range []string{"general", "policy"} {
		if pv, ok := rm[key]; ok && !isDefaultSentinel(pv) {
			if pm, ok := pv.(map[string]any); ok {
				if rule.General == nil {
					rule.General = &Policy{}
				}
				applyPolicyMap(rule.General, pm, false, prefix+"."+key, prof, source, warnings)
				prof.FieldSources[prefix+"."+key] = source
				policyProvided = true
			} else {
				*warnings = append(*warnings, ConfigWarning{
					Code:     WarnInvalidValueFallback,
					Scope:    scope,
					Field:    prefix + "." + key,
					RawValue: fmt.Sprintf("%v", pv),
					Fallback: "previous policy",
					Message:  fmt.Sprintf("invalid %s.%s (expected object); keeping previous value", prefix, key),
				})
			}
		}
	}

	// Per-power-plan overrides inside ThreadRule (Model 2A: power-saver / balanced / performance).
	if ppv, ok := rm["power_plans"]; ok && !isDefaultSentinel(ppv) {
		if ppm, ok := ppv.(map[string]any); ok {
			applyRulePowerPlanField(&rule.PowerPlans.PowerSaver, ppm, "power-saver", prefix, prof, source, warnings)
			applyRulePowerPlanField(&rule.PowerPlans.Balanced, ppm, "balanced", prefix, prof, source, warnings)
			applyRulePowerPlanField(&rule.PowerPlans.Performance, ppm, "performance", prefix, prof, source, warnings)
			if !rule.PowerPlans.IsEmpty() {
				policyProvided = true
			}
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".power_plans",
				RawValue: fmt.Sprintf("%v", ppv),
				Fallback: "previous power_plans",
				Message:  fmt.Sprintf("expected object for %s.power_plans; keeping previous value", prefix),
			})
		}
	}

	// Action: explicit action wins; otherwise if policy/general/power_plans was provided -> "apply";
	// for new native rules without policy -> "protect"; for new custom rules -> "apply".
	if av, ok := rm["action"]; ok && !isDefaultSentinel(av) {
		if s, ok := av.(string); ok {
			act := ThreadAction(strings.ToLower(strings.TrimSpace(s)))
			switch act {
			case ThreadActionProtect, ThreadActionInherit, ThreadActionApply:
				rule.Action = act
				prof.FieldSources[prefix+".action"] = source
			default:
				fb := ThreadActionProtect
				if defaultCat == ThreadCategoryCustom {
					fb = ThreadActionInherit
				}
				*warnings = append(*warnings, ConfigWarning{
					Code:     WarnInvalidValueFallback,
					Scope:    scope,
					Field:    prefix + ".action",
					RawValue: s,
					Fallback: string(fb),
					Message:  fmt.Sprintf("unknown thread action %q (expected protect|inherit|apply); falling back to %s", s, fb),
				})
				rule.Action = fb
			}
		}
	} else if policyProvided {
		rule.Action = ThreadActionApply
	} else if isNew {
		if rule.EffectiveCategory() == ThreadCategoryCustom {
			rule.Action = ThreadActionApply
		} else {
			rule.Action = ThreadActionProtect
		}
	}

	if rule.EffectiveAction() == ThreadActionApply && rule.General == nil && rule.Policy == nil && rule.PowerPlans.IsEmpty() {
		fb := ThreadActionProtect
		if rule.EffectiveCategory() == ThreadCategoryCustom {
			fb = ThreadActionInherit
		}
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    scope,
			Field:    prefix + ".action",
			RawValue: "apply",
			Fallback: string(fb),
			Message:  fmt.Sprintf("%s has action=apply without general/policy/power_plans; falling back to %s", prefix, fb),
		})
		rule.Action = fb
	}

	return true
}

func applyRulePowerPlanField(dst **Policy, ppm map[string]any, planKey, rulePrefix string, prof *Profile, source string, warnings *[]ConfigWarning) {
	v, ok := ppm[planKey]
	if !ok || isDefaultSentinel(v) {
		return
	}
	prefix := rulePrefix + ".power_plans." + planKey
	pm, ok := v.(map[string]any)
	if !ok {
		prof.FieldSources[prefix] = "fallback"
		*warnings = append(*warnings, ConfigWarning{
			Code:     WarnInvalidValueFallback,
			Scope:    "profile:" + prof.Name,
			Field:    prefix,
			RawValue: fmt.Sprintf("%v", v),
			Fallback: "default",
			Message:  fmt.Sprintf("expected object or \"default\" for %s; keeping default", prefix),
		})
		return
	}
	if len(pm) == 0 {
		return
	}
	if *dst == nil {
		*dst = &Policy{}
	}
	applyPolicyMap(*dst, pm, true, prefix, prof, source, warnings)
}

func parseThreadMatchMap(matchMap map[string]any, scope, prefix string, warnings *[]ConfigWarning) (ThreadMatch, bool) {
	var tm ThreadMatch

	if sv, ok := matchMap["scheduler"]; ok && !isDefaultSentinel(sv) {
		if s, ok := sv.(string); ok {
			norm, err := NormalizeScheduler(s)
			if err != nil {
				*warnings = append(*warnings, ConfigWarning{
					Code:     WarnInvalidValueFallback,
					Scope:    scope,
					Field:    prefix + ".scheduler",
					RawValue: s,
					Fallback: "skipped",
					Message:  fmt.Sprintf("invalid scheduler %q in %s; skipping entry", s, prefix),
				})
				return ThreadMatch{}, false
			}
			tm.Scheduler = norm
		}
	}

	if pv, ok := matchMap["priority"]; ok && !isDefaultSentinel(pv) {
		if n, ok := asInt(pv); ok && n >= 1 && n <= 99 {
			tm.Priority = intPtr(n)
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".priority",
				RawValue: fmt.Sprintf("%v", pv),
				Fallback: "ignored",
				Message:  fmt.Sprintf("invalid %s.priority %v (expected 1..99); ignoring", prefix, pv),
			})
		}
	}

	if mpv, ok := matchMap["min_priority"]; ok && !isDefaultSentinel(mpv) {
		if n, ok := asInt(mpv); ok && n >= 1 && n <= 99 {
			tm.MinPriority = intPtr(n)
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".min_priority",
				RawValue: fmt.Sprintf("%v", mpv),
				Fallback: "ignored",
				Message:  fmt.Sprintf("invalid %s.min_priority %v (expected 1..99); ignoring", prefix, mpv),
			})
		}
	}

	if nv, ok := matchMap["nice"]; ok && !isDefaultSentinel(nv) {
		if n, ok := asInt(nv); ok && n >= -20 && n <= 19 {
			tm.Nice = intPtr(n)
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".nice",
				RawValue: fmt.Sprintf("%v", nv),
				Fallback: "ignored",
				Message:  fmt.Sprintf("invalid %s.nice %v (expected -20..19); ignoring", prefix, nv),
			})
		}
	}

	if cv, ok := matchMap["comm_regex"]; ok && !isDefaultSentinel(cv) {
		if s, ok := cv.(string); ok {
			tm.CommRegex = s
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".comm_regex",
				RawValue: fmt.Sprintf("%v", cv),
				Fallback: "ignored",
				Message:  fmt.Sprintf("invalid %s.comm_regex %v (expected string); ignoring", prefix, cv),
			})
		}
	}

	if mv, ok := matchMap["main_thread"]; ok && !isDefaultSentinel(mv) {
		if b, ok := mv.(bool); ok {
			tm.MainThread = boolPtr(b)
		} else {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    prefix + ".main_thread",
				RawValue: fmt.Sprintf("%v", mv),
				Fallback: "ignored",
				Message:  fmt.Sprintf("invalid %s.main_thread %v (expected bool); ignoring", prefix, mv),
			})
		}
	}

	if !tm.HasSelector() {
		*warnings = append(*warnings, ConfigWarning{
			Code:    WarnInvalidValueFallback,
			Scope:   scope,
			Field:   prefix,
			Message: fmt.Sprintf("%s must specify at least scheduler, comm_regex, or main_thread; skipping entry", prefix),
		})
		return ThreadMatch{}, false
	}

	return tm, true
}

func parseOverrides(v any, scope string, warnings *[]ConfigWarning) ([]OverrideRule, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var ovs []OverrideRule
	if err := json.Unmarshal(raw, &ovs); err != nil {
		return nil, err
	}
	valid := make([]OverrideRule, 0, len(ovs))
	for i := range ovs {
		ov := ovs[i]
		if ov.Policy == nil && ov.Cap == nil && ov.ForceAffinity == "" {
			*warnings = append(*warnings, ConfigWarning{
				Code:    WarnInvalidValueFallback,
				Scope:   scope,
				Field:   fmt.Sprintf("overrides[%d]", i),
				Message: fmt.Sprintf("overrides[%d] has neither policy, cap, nor force_affinity; skipping", i),
			})
			continue
		}
		if ov.Policy != nil {
			if err := ValidatePolicy(ov.Policy, true); err != nil {
				*warnings = append(*warnings, ConfigWarning{
					Code:    WarnInvalidValueFallback,
					Scope:   scope,
					Field:   fmt.Sprintf("overrides[%d].policy", i),
					Message: fmt.Sprintf("invalid overrides[%d].policy (%v); skipping override", i, err),
				})
				continue
			}
		}
		if ov.Cap != nil {
			if err := ValidatePolicy(ov.Cap, true); err != nil {
				*warnings = append(*warnings, ConfigWarning{
					Code:    WarnInvalidValueFallback,
					Scope:   scope,
					Field:   fmt.Sprintf("overrides[%d].cap", i),
					Message: fmt.Sprintf("invalid overrides[%d].cap (%v); skipping override", i, err),
				})
				continue
			}
		}
		if ov.ForceAffinity != "" && !topology.IsValidRole(ov.ForceAffinity) {
			*warnings = append(*warnings, ConfigWarning{
				Code:     WarnInvalidValueFallback,
				Scope:    scope,
				Field:    fmt.Sprintf("overrides[%d].force_affinity", i),
				RawValue: string(ov.ForceAffinity),
				Fallback: "cleared",
				Message:  fmt.Sprintf("unknown force_affinity role %q; clearing force_affinity", ov.ForceAffinity),
			})
			ov.ForceAffinity = ""
		}
		valid = append(valid, ov)
	}
	return valid, nil
}

// ValidatePolicy normalizes and validates a Policy struct.
// Applications are allowed the full Linux RT range [1..99]; RT recommendations (> 40 and
// compositor ceiling) are reported as separate ConfigWarnings via CheckPolicyRTWarnings.
func ValidatePolicy(p *Policy, allowPartial bool) error {
	if p.Scheduler == "" {
		if !allowPartial {
			p.Scheduler = SchedOther
		}
	} else {
		norm, err := NormalizeScheduler(string(p.Scheduler))
		if err != nil {
			return err
		}
		p.Scheduler = norm
	}

	if p.Scheduler.IsRT() {
		if p.Priority < 1 || p.Priority > 99 {
			return fmt.Errorf("RT scheduler %s requires priority in [1..99], got %d", p.Scheduler, p.Priority)
		}
		if p.Nice != nil {
			return fmt.Errorf("RT scheduler %s cannot set nice", p.Scheduler)
		}
	} else {
		if p.Priority != 0 {
			return fmt.Errorf("non-RT scheduler %q cannot set RT priority %d", p.Scheduler, p.Priority)
		}
		if p.Nice != nil && (*p.Nice < -20 || *p.Nice > 19) {
			return fmt.Errorf("nice must be in [-20..19], got %d", *p.Nice)
		}
	}

	if p.Affinity != "" && !topology.IsValidRole(p.Affinity) {
		return fmt.Errorf("invalid affinity role %q", p.Affinity)
	}
	if !allowPartial && p.Affinity == "" {
		p.Affinity = topology.RoleAll
	}
	return nil
}

// CheckPolicyRTWarnings inspects a resolved Policy and emits up to TWO independent warnings:
//  1. WarnRTAboveRecommended: RT priority > 40 (IRQ/driver threads start at FIFO 50; higher numbers add no speed).
//  2. WarnCompositorCeilingExceeded: compositor_boost is enabled and priority + compositor.step > compositor.max_priority.
func CheckPolicyRTWarnings(cfg *GlobalConfig, scope, field string, pol Policy) []ConfigWarning {
	if !pol.Scheduler.IsRT() {
		return nil
	}
	var warns []ConfigWarning
	if pol.Priority > RecommendedMaxAppRT {
		warns = append(warns, ConfigWarning{
			Code:     WarnRTAboveRecommended,
			Scope:    scope,
			Field:    field,
			RawValue: fmt.Sprintf("%s %d", pol.Scheduler, pol.Priority),
			Message: fmt.Sprintf(
				"RT priority %d exceeds recommended range 1..%d for applications: Linux IRQ/driver threads start at FIFO 50, higher RT numbers do not add performance (they only order preemption among RT threads), and exceeding drivers may freeze the system",
				pol.Priority, RecommendedMaxAppRT,
			),
		})
	}

	compBoost := true
	if pol.CompositorBoost != nil {
		compBoost = *pol.CompositorBoost
	}
	if cfg != nil && cfg.Compositor.IsEnabled() && compBoost {
		step := cfg.Compositor.Step
		if step <= 0 {
			step = DefaultCompositorStep
		}
		maxComp := cfg.Compositor.MaxPriority
		if maxComp <= 0 {
			maxComp = DefaultCompositorMaxPrio
		}
		if pol.Priority+step > maxComp {
			warns = append(warns, ConfigWarning{
				Code:     WarnCompositorCeilingExceeded,
				Scope:    scope,
				Field:    field,
				RawValue: fmt.Sprintf("%s %d", pol.Scheduler, pol.Priority),
				Message: fmt.Sprintf(
					"compositor will NOT rise above compositor.max_priority=%d to stay +%d above this workload (%s %d); Consumer > Producer invariant may be violated",
					maxComp, step, pol.Scheduler, pol.Priority,
				),
			})
		}
	}
	return warns
}

func collectProfileRTWarnings(cfg *GlobalConfig, prof *Profile) []ConfigWarning {
	scope := "profile:" + prof.Name
	var warns []ConfigWarning

	// 1. general policy
	warns = append(warns, CheckPolicyRTWarnings(cfg, scope, "general", prof.General)...)

	// 2. power_plans patches resolved against general
	checkPlan := func(planName string, patch *Policy) {
		if patch == nil {
			return
		}
		merged := mergePolicyPatch(prof.General, *patch)
		// Only warn if the plan itself introduces/configures RT (avoid duplicate warns when general already warned and plan didn't touch scheduler/priority/compositor_boost).
		if patch.Scheduler == "" && patch.Priority == 0 && patch.CompositorBoost == nil {
			return
		}
		warns = append(warns, CheckPolicyRTWarnings(cfg, scope, "power_plans."+planName, merged)...)
	}
	checkPlan("power-saver", prof.PowerPlans.PowerSaver)
	checkPlan("balanced", prof.PowerPlans.Balanced)
	checkPlan("performance", prof.PowerPlans.Performance)

	// 3. context overrides
	for i, ov := range prof.Overrides {
		if ov.Policy != nil {
			merged := mergePolicyPatch(prof.General, *ov.Policy)
			warns = append(warns, CheckPolicyRTWarnings(cfg, scope, fmt.Sprintf("overrides[%d].policy", i), merged)...)
		}
	}

	// 4. thread_rules (Model 2A: check general and every configured power_plan; RT defaults to compositor_boost=true)
	checkThreadRuleRT := func(section string, rules []ThreadRule, defaultBoostForRT bool) {
		for i, tr := range rules {
			if !tr.IsEnabled() || tr.EffectiveAction() != ThreadActionApply {
				continue
			}
			ruleLoc := fmt.Sprintf("%s[%d]", section, i)
			if tr.Name != "" {
				ruleLoc = section + "." + tr.Name
			}
			base := Policy{Scheduler: SchedOther, Affinity: topology.RoleAll}
			if g := tr.EffectiveGeneral(); g != nil {
				base = g.Clone()
				if base.Scheduler == "" {
					base.Scheduler = SchedOther
				}
				if base.Scheduler.IsRT() && base.CompositorBoost == nil {
					base.CompositorBoost = boolPtr(defaultBoostForRT)
				}
				warns = append(warns, CheckPolicyRTWarnings(cfg, scope, ruleLoc+".general", base)...)
			}
			checkRulePlan := func(planName string, patch *Policy) {
				if patch == nil {
					return
				}
				if patch.Scheduler == "" && patch.Priority == 0 && patch.CompositorBoost == nil {
					return
				}
				merged := mergePolicyPatch(base, *patch)
				if merged.Scheduler.IsRT() && patch.CompositorBoost == nil && !defaultBoostForRT {
					merged.CompositorBoost = boolPtr(false)
				}
				warns = append(warns, CheckPolicyRTWarnings(cfg, scope, ruleLoc+".power_plans."+planName, merged)...)
			}
			checkRulePlan("power-saver", tr.PowerPlans.PowerSaver)
			checkRulePlan("balanced", tr.PowerPlans.Balanced)
			checkRulePlan("performance", tr.PowerPlans.Performance)
		}
	}
	checkThreadRuleRT("thread_rules", prof.ThreadRules, true)
	checkThreadRuleRT("protected_threads", prof.ProtectedThreads, false)

	return warns
}

func mergePolicyPatch(base, patch Policy) Policy {
	out := base.Clone()
	if patch.Scheduler != "" {
		out.Scheduler = patch.Scheduler
		if patch.Scheduler.IsRT() {
			out.Priority = patch.Priority
			out.Nice = nil
			if patch.CompositorBoost != nil {
				out.CompositorBoost = boolPtr(*patch.CompositorBoost)
			} else {
				out.CompositorBoost = boolPtr(true)
			}
		} else {
			out.Priority = 0
			if patch.Nice != nil {
				out.Nice = intPtr(*patch.Nice)
			}
			if patch.CompositorBoost != nil {
				out.CompositorBoost = boolPtr(*patch.CompositorBoost)
			} else {
				out.CompositorBoost = boolPtr(false)
			}
		}
	} else {
		if patch.Priority != 0 && out.Scheduler.IsRT() {
			out.Priority = patch.Priority
		}
		if patch.Nice != nil && !out.Scheduler.IsRT() {
			out.Nice = intPtr(*patch.Nice)
		}
		if patch.CompositorBoost != nil {
			out.CompositorBoost = boolPtr(*patch.CompositorBoost)
		}
	}
	if patch.Affinity != "" {
		out.Affinity = patch.Affinity
	}
	return out
}

func isDefaultSentinel(v any) bool {
	s, ok := v.(string)
	return ok && strings.EqualFold(strings.TrimSpace(s), "default")
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if math.Trunc(n) != n {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

func asStringSlice(v any) ([]string, error) {
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("expected array of strings")
	}
	out := make([]string, 0, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("element %d must be a string", i)
		}
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

func boolPtr(b bool) *bool { return &b }
func intPtr(n int) *int    { return &n }
