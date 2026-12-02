package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	hjson "github.com/hjson/hjson-go/v4"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

const (
	DefaultSocketPath      = "/run/unfaird/control.sock"
	DefaultProfilesDir     = "profiles.d"
	DefaultLogLevel        = "info"
	DefaultDebounceMS      = 100
	DefaultResyncMS        = 1000
	DefaultAnanicyRulesDir = "/etc/ananicy.d"
	DefaultAnanicyBin      = "ananicy-cpp"
	MaxSafeCompPrio        = 49 // Strictly below Linux IRQ kernel threads (FIFO 50).
)

// Load parses config.hjson and all *.hjson profiles in its profiles_dir.
func Load(configPath string) (*GlobalConfig, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", configPath, err)
	}

	var cfg GlobalConfig
	if err := hjson.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("config: parse %s: %w", configPath, err)
	}
	cfg.ConfigPath = configPath

	if err := applyGlobalDefaultsAndValidate(&cfg); err != nil {
		return nil, err
	}

	profilesDir := cfg.ProfilesDir
	if !filepath.IsAbs(profilesDir) {
		profilesDir = filepath.Join(filepath.Dir(configPath), profilesDir)
	}

	profiles, err := loadProfilesDir(profilesDir)
	if err != nil {
		return nil, err
	}
	cfg.Profiles = profiles

	return &cfg, nil
}

func applyGlobalDefaultsAndValidate(cfg *GlobalConfig) error {
	if cfg.SocketPath == "" {
		cfg.SocketPath = DefaultSocketPath
	}
	if cfg.ProfilesDir == "" {
		cfg.ProfilesDir = DefaultProfilesDir
	}
	if cfg.LogLevel == "" {
		cfg.LogLevel = DefaultLogLevel
	}
	if cfg.RTTimeLimit == nil {
		cfg.RTTimeLimit = &RTTimeLimit{Microseconds: DefaultRTTimeLimitUS}
	}
	if strings.TrimSpace(cfg.Ananicy.RulesDir) == "" {
		cfg.Ananicy.RulesDir = DefaultAnanicyRulesDir
	}
	if strings.TrimSpace(cfg.Ananicy.ReloadBin) == "" {
		cfg.Ananicy.ReloadBin = DefaultAnanicyBin
	}

	// Compositor defaults & validation.
	if cfg.Compositor.Scheduler == "" {
		cfg.Compositor.Scheduler = SchedRR
	} else {
		norm, err := NormalizeScheduler(string(cfg.Compositor.Scheduler))
		if err != nil {
			return fmt.Errorf("config: compositor.scheduler: %w", err)
		}
		if !norm.IsRT() {
			return fmt.Errorf("config: compositor.scheduler must be RR or FIFO, got %q", norm)
		}
		cfg.Compositor.Scheduler = norm
	}
	if cfg.Compositor.Step == 0 {
		cfg.Compositor.Step = 2
	}
	if cfg.Compositor.Step < 1 {
		return fmt.Errorf("config: compositor.step must be >= 1, got %d", cfg.Compositor.Step)
	}
	if cfg.Compositor.XWaylandStep == 0 {
		cfg.Compositor.XWaylandStep = 1
	}
	if cfg.Compositor.XWaylandStep < 1 {
		return fmt.Errorf("config: compositor.xwayland_step must be >= 1, got %d", cfg.Compositor.XWaylandStep)
	}
	if cfg.Compositor.MaxPriority == 0 {
		cfg.Compositor.MaxPriority = 45
	}
	if cfg.Compositor.MaxPriority < 1 || cfg.Compositor.MaxPriority > MaxSafeCompPrio {
		return fmt.Errorf("config: compositor.max_priority must be in [1..%d] (below IRQ FF 50), got %d", MaxSafeCompPrio, cfg.Compositor.MaxPriority)
	}

	// Protected threads whitelist.
	if cfg.ProtectedThreads == nil {
		cfg.ProtectedThreads = DefaultProtectedThreads()
	} else {
		for i := range cfg.ProtectedThreads {
			norm, err := NormalizeScheduler(string(cfg.ProtectedThreads[i].Scheduler))
			if err != nil {
				return fmt.Errorf("config: protected_threads[%d].scheduler: %w", i, err)
			}
			cfg.ProtectedThreads[i].Scheduler = norm
			if cfg.ProtectedThreads[i].Priority != nil && cfg.ProtectedThreads[i].MinPriority != nil {
				return fmt.Errorf("config: protected_threads[%d] cannot specify both priority and min_priority", i)
			}
			if cfg.ProtectedThreads[i].Priority != nil {
				p := *cfg.ProtectedThreads[i].Priority
				if !norm.IsRT() || p < 1 || p > 99 {
					return fmt.Errorf("config: protected_threads[%d].priority=%d invalid for %s", i, p, norm)
				}
			}
			if cfg.ProtectedThreads[i].MinPriority != nil {
				mp := *cfg.ProtectedThreads[i].MinPriority
				if !norm.IsRT() || mp < 1 || mp > 99 {
					return fmt.Errorf("config: protected_threads[%d].min_priority=%d invalid for %s", i, mp, norm)
				}
			}
			if cfg.ProtectedThreads[i].Nice != nil {
				n := *cfg.ProtectedThreads[i].Nice
				if n < -20 || n > 19 {
					return fmt.Errorf("config: protected_threads[%d].nice=%d out of [-20..19]", i, n)
				}
			}
		}
	}

	// Global caps validation.
	for i := range cfg.GlobalCaps {
		gc := &cfg.GlobalCaps[i]
		if gc.Cap == nil && gc.ForceAffinity == "" && !gc.DisableCompositorBoost {
			return fmt.Errorf("config: global_caps[%d] must specify at least one of cap, force_affinity, or disable_compositor_boost", i)
		}
		if gc.Cap != nil {
			if err := validatePolicy(gc.Cap, true); err != nil {
				return fmt.Errorf("config: global_caps[%d].cap: %w", i, err)
			}
		}
		if gc.ForceAffinity != "" && !topology.IsValidRole(gc.ForceAffinity) {
			return fmt.Errorf("config: global_caps[%d].force_affinity: invalid role %q", i, gc.ForceAffinity)
		}
	}

	return nil
}

func loadProfilesDir(dir string) ([]*Profile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("config: read profiles_dir %s: %w", dir, err)
	}

	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasSuffix(strings.ToLower(name), ".hjson") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	slices.Sort(files)

	seenNames := make(map[string]string, len(files))
	profiles := make([]*Profile, 0, len(files))

	for _, file := range files {
		p, err := LoadProfileFile(file)
		if err != nil {
			return nil, err
		}
		if prev, dup := seenNames[p.Name]; dup {
			return nil, fmt.Errorf("config: duplicate profile name %q in %s and %s", p.Name, prev, file)
		}
		seenNames[p.Name] = file
		if p.IsEnabled() {
			profiles = append(profiles, p)
		}
	}

	// Deterministic matching priority: higher PriorityOrder first, then lexical Name.
	slices.SortStableFunc(profiles, func(a, b *Profile) int {
		if a.PriorityOrder != b.PriorityOrder {
			return b.PriorityOrder - a.PriorityOrder
		}
		return strings.Compare(a.Name, b.Name)
	})

	return profiles, nil
}

// LoadProfileFile parses and validates a single *.hjson profile file.
func LoadProfileFile(path string) (*Profile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read profile %s: %w", path, err)
	}
	var p Profile
	if err := hjson.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("config: parse profile %s: %w", path, err)
	}
	p.SourceFile = path

	if err := validateProfile(&p); err != nil {
		return nil, fmt.Errorf("config: validate profile %s: %w", path, err)
	}
	return &p, nil
}

func validateProfile(p *Profile) error {
	if strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("name is required")
	}

	if p.WorkerMode == "" {
		p.WorkerMode = WorkerOneshot
	}
	if p.WorkerMode != WorkerOneshot && p.WorkerMode != WorkerRolling {
		return fmt.Errorf("worker_mode must be oneshot or rolling, got %q", p.WorkerMode)
	}
	if p.WorkerMode == WorkerRolling {
		if p.DebounceMS == 0 {
			p.DebounceMS = DefaultDebounceMS
		}
		if p.ResyncMS == 0 {
			p.ResyncMS = DefaultResyncMS
		}
		if p.DebounceMS < 0 || p.ResyncMS < 0 {
			return fmt.Errorf("debounce_ms and resync_ms must be >= 0")
		}
	}
	if p.RTDelayMS < 0 {
		return fmt.Errorf("rt_delay_ms must be >= 0, got %d", p.RTDelayMS)
	}

	if err := compileMatchSpec(&p.Match); err != nil {
		return fmt.Errorf("match: %w", err)
	}

	if err := validatePolicy(&p.Base, true); err != nil {
		return fmt.Errorf("base: %w", err)
	}
	if p.Base.Affinity == "" {
		p.Base.Affinity = topology.RoleAll
	}

	for i := range p.Overrides {
		ov := &p.Overrides[i]
		if ov.Policy == nil && ov.Cap == nil && ov.ForceAffinity == "" {
			return fmt.Errorf("overrides[%d]: must specify at least one of policy, cap, or force_affinity", i)
		}
		if ov.Policy != nil {
			if err := validatePolicy(ov.Policy, false); err != nil {
				return fmt.Errorf("overrides[%d].policy: %w", i, err)
			}
		}
		if ov.Cap != nil {
			if err := validatePolicy(ov.Cap, true); err != nil {
				return fmt.Errorf("overrides[%d].cap: %w", i, err)
			}
		}
		if ov.ForceAffinity != "" && !topology.IsValidRole(ov.ForceAffinity) {
			return fmt.Errorf("overrides[%d].force_affinity: invalid role %q", i, ov.ForceAffinity)
		}
	}

	return nil
}

func compileMatchSpec(m *MatchSpec) error {
	if m.CommRegex == "" && m.ExeRegex == "" && m.CmdlineRegex == "" {
		return fmt.Errorf("at least one of comm_regex, exe_regex, or cmdline_regex is required")
	}
	var err error
	if m.CommRegex != "" {
		if m.commRe, err = regexp.Compile(m.CommRegex); err != nil {
			return fmt.Errorf("invalid comm_regex: %w", err)
		}
	}
	if m.ExeRegex != "" {
		if m.exeRe, err = regexp.Compile(m.ExeRegex); err != nil {
			return fmt.Errorf("invalid exe_regex: %w", err)
		}
	}
	if m.CmdlineRegex != "" {
		if m.cmdlineRe, err = regexp.Compile(m.CmdlineRegex); err != nil {
			return fmt.Errorf("invalid cmdline_regex: %w", err)
		}
	}
	if m.ExcludeCmdlineRegex != "" {
		if m.excludeRe, err = regexp.Compile(m.ExcludeCmdlineRegex); err != nil {
			return fmt.Errorf("invalid exclude_cmdline_regex: %w", err)
		}
	}
	return nil
}

func validatePolicy(pol *Policy, requireScheduler bool) error {
	if pol.Scheduler != "" || requireScheduler {
		norm, err := NormalizeScheduler(string(pol.Scheduler))
		if err != nil {
			return err
		}
		pol.Scheduler = norm
	}

	if pol.Scheduler != "" {
		if pol.Scheduler.IsRT() {
			if pol.Priority < 1 || pol.Priority > 99 {
				return fmt.Errorf("RT scheduler %s requires priority in [1..99], got %d", pol.Scheduler, pol.Priority)
			}
			if pol.Nice != nil {
				return fmt.Errorf("RT scheduler %s cannot specify nice", pol.Scheduler)
			}
		} else {
			if pol.Priority != 0 {
				return fmt.Errorf("non-RT scheduler %s cannot specify RT priority %d", pol.Scheduler, pol.Priority)
			}
			if pol.Nice != nil && (*pol.Nice < -20 || *pol.Nice > 19) {
				return fmt.Errorf("nice must be in [-20..19], got %d", *pol.Nice)
			}
		}
	} else {
		if pol.Priority != 0 {
			return fmt.Errorf("priority requires scheduler to be set")
		}
		if pol.Nice != nil && (*pol.Nice < -20 || *pol.Nice > 19) {
			return fmt.Errorf("nice must be in [-20..19], got %d", *pol.Nice)
		}
	}

	if pol.Affinity != "" && !topology.IsValidRole(pol.Affinity) {
		return fmt.Errorf("invalid affinity role %q", pol.Affinity)
	}
	return nil
}
