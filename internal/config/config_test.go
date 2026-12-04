package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/topology"
)

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func hasWarningCode(warnings []ConfigWarning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func loadSampleConfig(t *testing.T) *GlobalConfig {
	t.Helper()
	dir := t.TempDir()

	writeTestFile(t, filepath.Join(dir, "config.hjson"), `
	{
	  socket_path: /run/unfaird/control.sock
	  profiles_defaults_dir: profiles/defaults
	  profiles_user_dir: profiles/user
	  enabled_profiles: [
	    "osu-lazer"
	    "vpn-sing-box"
	    "vpn-weak-client"
	  ]
	  compositor: {
	    enabled: true
	    scheduler: RR
	    step: 2
	    xwayland_step: 1
	    max_priority: 45
	  }
	}
	`)

	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "osu-lazer.hjson"), `
	{
	  name: osu-lazer
	  description: "osu! rhythm game"
	  tags: [
	    game
	    rt_candidate
	  ]
	  worker_mode: rolling
	  debounce_ms: 100
	  resync_ms: 1000
	  match: {
	    comm_regex: "(?i)^osu!"
	    cmdline_regex: "(?i)(osu!|osu-lazer|osu\\.AppImage)"
	    exclude_cmdline_regex: "(?i)grep"
	  }
	  general: {
	    scheduler: OTHER
	    nice: -20
	    affinity: all
	  }
	  power_plans: {
	    power-saver: {
	      nice: -5
	    }
	    performance: {
	      scheduler: FIFO
	      priority: 1
	      affinity: p_cores_phys
	      compositor_boost: true
	    }
	  }
	}
	`)

	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "vpn-sing-box.hjson"), `
	{
	  name: vpn-sing-box
	  tags: ["vpn", "network"]
	  worker_mode: oneshot
	  match: {
	    comm_regex: "(?i)^sing-box$"
	  }
	  general: {
	    scheduler: OTHER
	    nice: -15
	    affinity: all
	  }
	  power_plans: {
	    power-saver: {
	      nice: -5
	    }
	  }
	  overrides: [
	    {
	      when: { active_tags_any: ["game", "streaming"] }
	      cap: { scheduler: "OTHER", nice: -10 }
	      reason: "Yield to active game or stream"
	    }
	    {
	      when: { active_tags_any: ["streaming"] }
	      cap: { scheduler: "OTHER", nice: -6 }
	      reason: "Yield even more to Sunshine"
	    }
	  ]
	}
	`)

	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "vpn-weak-client.hjson"), `
	{
	  name: vpn-weak-client
	  tags: ["vpn"]
	  worker_mode: oneshot
	  match: {
	    comm_regex: "^weakvpn$"
	  }
	  general: {
	    scheduler: OTHER
	    nice: -5
	    affinity: all
	  }
	  overrides: [
	    {
	      when: { active_tags_any: ["game"] }
	      cap: { scheduler: "OTHER", nice: -10 }
	      reason: "Cap should never raise nice -5 to -10"
	    }
	  ]
	}
	`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load sample config: %v", err)
	}
	return cfg
}

func TestMatcherLogicalANDAndHardcodedSelfExclusion(t *testing.T) {
	cfg := loadSampleConfig(t)

	// Logical AND: comm matches osu! AND cmdline matches osu! -> match.
	p := cfg.MatchProcessWithSelfPID(ProcessIdentity{
		PID:     4242,
		Comm:    "osu!",
		Exe:     "/tmp/.mount_osu/osu!",
		Cmdline: "/tmp/.mount_osu/osu! --wayland",
	}, 1000)
	if p == nil || p.Name != "osu-lazer" {
		t.Fatalf("expected osu-lazer match, got %v", p)
	}

	// Logical AND failure: comm matches, cmdline does NOT -> no match.
	p = cfg.MatchProcessWithSelfPID(ProcessIdentity{
		PID:     4243,
		Comm:    "osu!",
		Exe:     "/usr/bin/other",
		Cmdline: "/usr/bin/other --foo",
	}, 1000)
	if p != nil {
		t.Fatalf("expected nil when cmdline_regex does not match (logical AND), got %s", p.Name)
	}

	// Exclude regex prevents match.
	p = cfg.MatchProcessWithSelfPID(ProcessIdentity{
		PID:     4244,
		Comm:    "osu!",
		Cmdline: "grep osu!",
	}, 1000)
	if p != nil {
		t.Fatalf("expected nil due to exclude_cmdline_regex, got %s", p.Name)
	}

	// Hardcoded self-exclusion by PID even if comm/cmdline somehow matched.
	p = cfg.MatchProcessWithSelfPID(ProcessIdentity{
		PID:     1000,
		Comm:    "osu!",
		Cmdline: "osu!",
	}, 1000)
	if p != nil {
		t.Fatalf("expected nil for self PID, got %s", p.Name)
	}

	// Hardcoded self-exclusion by binary name "unfaird".
	p = cfg.MatchProcessWithSelfPID(ProcessIdentity{
		PID:     5555,
		Comm:    "unfaird",
		Exe:     "/usr/local/bin/unfaird",
		Cmdline: "unfaird inspect osu!",
	}, 1000)
	if p != nil {
		t.Fatalf("expected nil for unfaird binary, got %s", p.Name)
	}
}

func TestResolveLiveHotSwapOsuPerformanceVsBalancedVsPowerSaver(t *testing.T) {
	cfg := loadSampleConfig(t)
	var osu *Profile
	for _, p := range cfg.Profiles {
		if p.Name == "osu-lazer" {
			osu = p
			break
		}
	}
	if osu == nil {
		t.Fatal("osu-lazer profile not found")
	}

	// Performance -> FIFO 1 + p_cores_phys + compositor_boost=true.
	perf := Resolve(cfg, osu, EnvContext{
		PowerProfile:    "performance",
		CompositorStack: "wayland",
	})
	if perf.Scheduler != SchedFIFO || perf.Priority != 1 || perf.Affinity != topology.RolePCoresPhys || !perf.CompositorBoost {
		t.Fatalf("unexpected performance contract: %+v", perf)
	}

	// Balanced -> inherits general (OTHER nice=-20 + affinity=all + compositor_boost=false).
	bal := Resolve(cfg, osu, EnvContext{
		PowerProfile:    "balanced",
		CompositorStack: "wayland",
	})
	if bal.Scheduler != SchedOther || bal.Nice != -20 || bal.Affinity != topology.RoleAll || bal.CompositorBoost {
		t.Fatalf("unexpected balanced contract: %+v", bal)
	}
	if perf.EqualTarget(bal) {
		t.Fatal("expected performance and balanced contracts to differ")
	}

	// Power-saver -> patches nice to -5 while keeping OTHER + affinity=all from general.
	ps := Resolve(cfg, osu, EnvContext{
		PowerProfile:    "power-saver",
		CompositorStack: "wayland",
	})
	if ps.Scheduler != SchedOther || ps.Nice != -5 || ps.Affinity != topology.RoleAll || ps.CompositorBoost {
		t.Fatalf("unexpected power-saver contract: %+v", ps)
	}
}

func TestResolveCapsStrictestWinsAndNeverRaises(t *testing.T) {
	cfg := loadSampleConfig(t)
	var vpn, weak *Profile
	for _, p := range cfg.Profiles {
		switch p.Name {
		case "vpn-sing-box":
			vpn = p
		case "vpn-weak-client":
			weak = p
		}
	}

	// Idle: sing-box stays at general nice -15.
	idle := Resolve(cfg, vpn, EnvContext{PowerProfile: "performance"})
	if idle.Scheduler != SchedOther || idle.Nice != -15 {
		t.Fatalf("idle vpn = %+v, want OTHER -15", idle)
	}

	// Game + streaming active: both caps (-10 and -6) match -> strictest (-6) must win.
	both := Resolve(cfg, vpn, EnvContext{
		PowerProfile: "performance",
		ActiveTags: map[string]struct{}{
			"game":      {},
			"streaming": {},
		},
	})
	if both.Scheduler != SchedOther || both.Nice != -6 {
		t.Fatalf("game+streaming vpn = %+v, want strictest cap OTHER -6", both)
	}

	// Weak VPN at nice -5 with cap -10 -> must NOT be raised to -10; stays -5.
	weakRes := Resolve(cfg, weak, EnvContext{
		PowerProfile: "performance",
		ActiveTags:   map[string]struct{}{"game": {}},
	})
	if weakRes.Scheduler != SchedOther || weakRes.Nice != -5 {
		t.Fatalf("weak vpn raised by cap! got %+v, want OTHER -5", weakRes)
	}
}

func TestSensorsPowerProfilesDisabledUsesGeneral(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["osu"]
	  sensors: { power_profiles: { enabled: false } }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "osu.hjson"), `{
	  name: "osu"
	  match: { comm_regex: "^osu!$" }
	  general: { scheduler: "OTHER", nice: -18, affinity: "all" }
	  power_plans: {
	    performance: { scheduler: "FIFO", priority: 1, affinity: "p_cores_phys", compositor_boost: true }
	  }
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Sensors.PowerProfiles.IsEnabled() {
		t.Fatal("expected sensors.power_profiles.enabled to be false")
	}
	c := Resolve(cfg, cfg.Profiles[0], EnvContext{PowerProfile: "performance"})
	if c.Scheduler != SchedOther || c.Nice != -18 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("when power_profiles sensor disabled, expected pure general policy (OTHER -18 all), got %+v", c)
	}
}

func TestOverlayDefaultsAndUserInheritanceWithDefaultKeywordAndFallback(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["osu"]
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "osu.hjson"), `{
	  name: "osu"
	  description: "default osu"
	  priority_order: 100
	  worker_mode: "rolling"
	  rt_delay_ms: 5000
	  match: { comm_regex: "^osu!$" }
	  general: { scheduler: "OTHER", nice: -20, affinity: "all" }
	  power_plans: {
	    power-saver: { nice: -5 }
	    performance: { scheduler: "FIFO", priority: 1, affinity: "p_cores_phys", compositor_boost: true }
	  }
	}`)
	// User overrides rt_delay_ms and ONLY performance.affinity, sets power-saver explicitly to "default",
	// and enters an invalid nice (-99) which MUST gracefully fall back to -20 with a WARN!
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "osu.hjson"), `{
	  rt_delay_ms: 2500
	  general: {
	    nice: -99
	  }
	  power_plans: {
	    power-saver: "default"
	    performance: {
	      affinity: "p_cores_all"
	    }
	  }
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load overlay: %v", err)
	}
	if len(cfg.Profiles) != 1 {
		t.Fatalf("expected 1 profile, got %d", len(cfg.Profiles))
	}
	osu := cfg.Profiles[0]
	if osu.RTDelayMS != 2500 || osu.FieldSources["rt_delay_ms"] != "user" {
		t.Fatalf("expected user rt_delay_ms=2500, got %d (src=%s)", osu.RTDelayMS, osu.FieldSources["rt_delay_ms"])
	}
	if osu.General.NiceValue() != -20 || osu.FieldSources["general.nice"] != "fallback" {
		t.Fatalf("expected graceful fallback to general.nice=-20, got %d (src=%s)", osu.General.NiceValue(), osu.FieldSources["general.nice"])
	}
	if !hasWarningCode(cfg.Warnings, WarnInvalidValueFallback) {
		t.Fatalf("expected invalid_value_fallback warning, got %+v", cfg.Warnings)
	}

	perf := Resolve(cfg, osu, EnvContext{PowerProfile: "performance"})
	if perf.Scheduler != SchedFIFO || perf.Priority != 1 || perf.Affinity != topology.RolePCoresAll || !perf.CompositorBoost {
		t.Fatalf("expected merged performance policy FIFO 1 p_cores_all comp=true, got %+v", perf)
	}
	ps := Resolve(cfg, osu, EnvContext{PowerProfile: "power-saver"})
	if ps.Scheduler != SchedOther || ps.Nice != -5 {
		t.Fatalf("expected power-saver='default' to inherit nice -5 from defaults, got %+v", ps)
	}
}

func TestCompositorValidationFallbacks(t *testing.T) {
	// 1. max_priority >= 50 falls back to 45 with warning.
	dir := t.TempDir()
	p1 := filepath.Join(dir, "max50.hjson")
	writeTestFile(t, p1, `{ compositor: { max_priority: 50 } }`)
	cfg1, err := Load(p1)
	if err != nil {
		t.Fatalf("Load max50: %v", err)
	}
	if cfg1.Compositor.MaxPriority != DefaultCompositorMaxPrio {
		t.Fatalf("max_priority = %d, want fallback %d", cfg1.Compositor.MaxPriority, DefaultCompositorMaxPrio)
	}
	if !hasWarningCode(cfg1.Warnings, WarnInvalidValueFallback) {
		t.Fatalf("expected fallback warning for max_priority >= 50, got %+v", cfg1.Warnings)
	}

	// 2. step <= xwayland_step falls back to step=2, xwayland_step=1 with warning.
	p2 := filepath.Join(dir, "badstep.hjson")
	writeTestFile(t, p2, `{ compositor: { step: 2, xwayland_step: 2 } }`)
	cfg2, err := Load(p2)
	if err != nil {
		t.Fatalf("Load badstep: %v", err)
	}
	if cfg2.Compositor.Step != DefaultCompositorStep || cfg2.Compositor.XWaylandStep != DefaultCompositorXWaylandStep {
		t.Fatalf("step/xwayland_step = %d/%d, want fallback 2/1", cfg2.Compositor.Step, cfg2.Compositor.XWaylandStep)
	}
	if !hasWarningCode(cfg2.Warnings, WarnInvalidValueFallback) {
		t.Fatalf("expected fallback warning for step <= xwayland_step, got %+v", cfg2.Warnings)
	}
}

func TestTwoIndependentRTWarnings(t *testing.T) {
	cfg := newDefaultGlobalConfig("")
	// Defaults: compositor.step=2, compositor.max_priority=45.

	// Case 1: FIFO 42 + compositor_boost=true -> > 40 (Warn #1), 42+2=44 <= 45 (NO Warn #2).
	w1 := CheckPolicyRTWarnings(cfg, "profile:test", "power_plans.performance", Policy{
		Scheduler:       SchedFIFO,
		Priority:        42,
		CompositorBoost: boolPtr(true),
	})
	if !hasWarningCode(w1, WarnRTAboveRecommended) || hasWarningCode(w1, WarnCompositorCeilingExceeded) {
		t.Fatalf("FIFO 42 comp=true: want ONLY rt_above_recommended, got %+v", w1)
	}

	// Case 2: FIFO 44 + compositor_boost=true -> BOTH Warn #1 (>40) AND Warn #2 (44+2=46 > 45).
	w2 := CheckPolicyRTWarnings(cfg, "profile:test", "power_plans.performance", Policy{
		Scheduler:       SchedFIFO,
		Priority:        44,
		CompositorBoost: boolPtr(true),
	})
	if !hasWarningCode(w2, WarnRTAboveRecommended) || !hasWarningCode(w2, WarnCompositorCeilingExceeded) {
		t.Fatalf("FIFO 44 comp=true: want BOTH warnings, got %+v", w2)
	}

	// Case 3: PipeWire-like FIFO 84 + compositor_boost=false -> ONLY Warn #1, NO compositor warning.
	w3 := CheckPolicyRTWarnings(cfg, "profile:pipewire", "general", Policy{
		Scheduler:       SchedFIFO,
		Priority:        84,
		CompositorBoost: boolPtr(false),
	})
	if !hasWarningCode(w3, WarnRTAboveRecommended) || hasWarningCode(w3, WarnCompositorCeilingExceeded) {
		t.Fatalf("FIFO 84 comp=false: want ONLY rt_above_recommended, got %+v", w3)
	}

	// Case 4: Low compositor ceiling (max_priority=30), FIFO 30 + comp=true -> ONLY Warn #2, NO Warn #1.
	lowCompCfg := newDefaultGlobalConfig("")
	lowCompCfg.Compositor.MaxPriority = 30
	w4 := CheckPolicyRTWarnings(lowCompCfg, "profile:game", "power_plans.performance", Policy{
		Scheduler:       SchedFIFO,
		Priority:        30,
		CompositorBoost: boolPtr(true),
	})
	if hasWarningCode(w4, WarnRTAboveRecommended) || !hasWarningCode(w4, WarnCompositorCeilingExceeded) {
		t.Fatalf("FIFO 30 with comp max=30: want ONLY compositor_ceiling_exceeded, got %+v", w4)
	}
}

func TestEnabledProfilesFiltersActiveProfiles(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["osu"]
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "osu.hjson"), `{
	  name: "osu"
	  match: { comm_regex: "^osu!$" }
	  general: { scheduler: "OTHER", nice: -20 }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "unused.hjson"), `{
	  name: "unused"
	  match: { comm_regex: "^unused$" }
	  general: { scheduler: "OTHER", nice: -10 }
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Profiles) != 1 || cfg.Profiles[0].Name != "osu" {
		t.Fatalf("expected only osu active, got %+v", cfg.Profiles)
	}
	if len(cfg.AvailableProfiles) != 2 {
		t.Fatalf("expected 2 available profiles, got %+v", cfg.AvailableProfiles)
	}
}

func TestRTTimeLimitParsingAndGracefulFallback(t *testing.T) {
	cases := []struct {
		name     string
		hjson    string
		wantUS   uint64
		wantWarn bool
	}{
		{name: "default_omitted", hjson: `{}`, wantUS: DefaultRTTimeLimitUS},
		{name: "duration_10s", hjson: `{ rt_time_limit: "10s" }`, wantUS: 10_000_000},
		{name: "duration_5000ms", hjson: `{ rt_time_limit: "5000ms" }`, wantUS: 5_000_000},
		{name: "integer_ms", hjson: `{ rt_time_limit: 10000 }`, wantUS: 10_000_000},
		{name: "zero_infinity", hjson: `{ rt_time_limit: 0 }`, wantUS: RTTimeLimitInfinity},
		{name: "string_infinity", hjson: `{ rt_time_limit: "infinity" }`, wantUS: RTTimeLimitInfinity},
		{name: "string_zero_infinity", hjson: `{ rt_time_limit: "0" }`, wantUS: RTTimeLimitInfinity},
		{name: "negative_ms_fallback", hjson: `{ rt_time_limit: -1 }`, wantUS: DefaultRTTimeLimitUS, wantWarn: true},
		{name: "invalid_string_fallback", hjson: `{ rt_time_limit: "not-a-duration" }`, wantUS: DefaultRTTimeLimitUS, wantWarn: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.hjson")
			writeTestFile(t, path, tc.hjson)
			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("Load(%s): %v", tc.hjson, err)
			}
			if got := cfg.RTTimeLimitUS(); got != tc.wantUS {
				t.Fatalf("RTTimeLimitUS() = %d, want %d", got, tc.wantUS)
			}
			if tc.wantWarn && !hasWarningCode(cfg.Warnings, WarnInvalidValueFallback) {
				t.Fatalf("expected invalid_value_fallback warning for %s, got %+v", tc.hjson, cfg.Warnings)
			}
		})
	}
}

func TestPerProfileNativeThreadsDefaultAndOverrideAction(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["custom-app"]
	}`)
	// Standalone user profile that omits `protected_threads` -> inherits DefaultProtectedThreads()!
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "custom-app.hjson"), `{
	  match: { comm_regex: "^myapp$" }
	  general: { scheduler: "OTHER", nice: -15 }
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	prof := cfg.Profiles[0]
	if len(prof.ProtectedThreads) != 3 || prof.FieldSources["protected_threads"] != "builtin" {
		t.Fatalf("expected builtin 3 protected thread rules, got %+v (src=%s)", prof.ProtectedThreads, prof.FieldSources["protected_threads"])
	}

	// Now user explicitly overrides native RR rule with a policy (action inferred as "apply"),
	// merging onto the matching builtin rule while preserving the other 2 untouched protected rules!
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "custom-app.hjson"), `{
	  match: { comm_regex: "^myapp$" }
	  general: { scheduler: "OTHER", nice: -15 }
	  protected_threads: [
	    {
	      name: "rt_audio_rr"
	      label: "Custom audio override"
	      policy: { scheduler: "FIFO", priority: 5 }
	    }
	  ]
	}`)
	cfg2, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load custom protected_threads: %v", err)
	}
	tr := cfg2.Profiles[0].ProtectedThreads
	if len(tr) != 3 {
		t.Fatalf("expected user overlay to preserve all 3 protected_threads, got %+v", tr)
	}
	if tr[1].EffectiveAction() != ThreadActionApply || tr[1].General == nil || tr[1].General.Scheduler != SchedFIFO || tr[1].General.Priority != 5 {
		t.Fatalf("unexpected overridden protected_threads[1]: %+v", tr[1])
	}
	if tr[0].EffectiveAction() != ThreadActionProtect || tr[2].EffectiveAction() != ThreadActionProtect {
		t.Fatalf("untouched protected_threads should stay protect: %+v", tr)
	}
}

func TestModel2A_ThreadRulesOverlayPowerPlansAndRTWarnings(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["game"]
	  compositor: { enabled: true, scheduler: "RR", step: 2, xwayland_step: 1, max_priority: 45 }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "game.hjson"), `{
	  match: { comm_regex: "^game$" }
	  general: { scheduler: "OTHER", nice: -5, affinity: "all" }
	  power_plans: {
	    power-saver: { nice: 0 }
	  }
	  thread_rules: [
	    {
	      name: "critical"
	      label: "Critical input & render"
	      match_any: [
	        { main_thread: true }
	        { comm_regex: "^(Draw|Update)$" }
	      ]
	      general: { scheduler: "OTHER", nice: -20, affinity: "all" }
	      power_plans: {
	        power-saver: { nice: -5 }
	        performance: { scheduler: "FIFO", priority: 1, affinity: "p_cores_phys", compositor_boost: true }
	      }
	    }
	    {
	      name: "gc"
	      label: "GC & Finalizer"
	      match: { comm_regex: "^\\.NET BGC$" }
	      general: { scheduler: "OTHER", nice: -15, affinity: "all" }
	      power_plans: {
	        power-saver: { nice: -5 }
	      }
	    }
	  ]
	}`)
	// User partially overrides ONLY critical's performance priority to 44 (triggering BOTH RT warnings)
	// and disables gc cleanly via enabled: false.
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "game.hjson"), `{
	  thread_rules: [
	    {
	      name: "critical"
	      power_plans: {
	        performance: { priority: 44 }
	      }
	    }
	    {
	      name: "gc"
	      enabled: false
	    }
	  ]
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !hasWarningCode(cfg.Warnings, WarnRTAboveRecommended) {
		t.Fatalf("expected rt_above_recommended warning for thread_rules.critical FIFO 44, got %+v", cfg.Warnings)
	}
	if !hasWarningCode(cfg.Warnings, WarnCompositorCeilingExceeded) {
		t.Fatalf("expected compositor_ceiling_exceeded warning for thread_rules.critical FIFO 44 (+2 > 45), got %+v", cfg.Warnings)
	}

	prof := cfg.Profiles[0]
	if len(prof.ThreadRules) != 2 {
		t.Fatalf("expected 2 thread_rules after overlay, got %+v", prof.ThreadRules)
	}
	if len(prof.ThreadRules[0].MatchAny) != 2 || prof.ThreadRules[0].MatchAny[0].MainThread == nil || !*prof.ThreadRules[0].MatchAny[0].MainThread {
		t.Fatalf("critical match_any should be inherited from defaults: %+v", prof.ThreadRules[0])
	}
	if prof.ThreadRules[1].IsEnabled() {
		t.Fatal("expected gc thread_rule to be disabled by user override")
	}

	// Resolve in performance: process baseline OTHER -5 all; critical -> FIFO 44 p_cores_phys; gc skipped (disabled).
	cPerf := Resolve(cfg, prof, EnvContext{PowerProfile: "performance", CompositorStack: "wayland"})
	if cPerf.Scheduler != SchedOther || cPerf.Nice != -5 {
		t.Fatalf("process baseline in performance = %+v, want OTHER -5", cPerf)
	}
	if !cPerf.HasRT() || cPerf.MaxRT() != 44 || cPerf.MaxBoostedRT() != 44 || !cPerf.HasPinnedAffinity() {
		t.Fatalf("expected HasRT=true MaxRT=44 MaxBoostedRT=44 HasPinnedAffinity=true, got %+v", cPerf)
	}
	if len(cPerf.ThreadRules) != 1 || cPerf.ThreadRules[0].Name != "critical" || cPerf.ThreadRules[0].Policy.Priority != 44 {
		t.Fatalf("resolved ThreadRules = %+v", cPerf.ThreadRules)
	}

	// Resolve in balanced: critical drops to its general OTHER -20 all -> HasRT=false!
	cBal := Resolve(cfg, prof, EnvContext{PowerProfile: "balanced", CompositorStack: "wayland"})
	if cBal.HasRT() || cBal.MaxBoostedRT() != 0 || cBal.HasPinnedAffinity() {
		t.Fatalf("expected no RT / no pin in balanced, got %+v", cBal)
	}
	if cBal.ThreadRules[0].Policy.Scheduler != SchedOther || cBal.ThreadRules[0].Policy.NiceValue() != -20 {
		t.Fatalf("critical in balanced = %+v, want OTHER -20", cBal.ThreadRules[0].Policy)
	}

	// Manual CLI override clears custom thread_rules so manual policy governs all non-protected threads.
	n10 := -10
	cManual := Resolve(cfg, prof, EnvContext{
		PowerProfile:    "performance",
		CompositorStack: "wayland",
		ManualOverride:  &Policy{Scheduler: SchedOther, Nice: &n10, Affinity: topology.RoleAll},
	})
	if cManual.HasRT() || len(cManual.ThreadRules) != 0 {
		t.Fatalf("manual override must clear RT thread_rules, got %+v", cManual)
	}
}

func TestProfileMeta_MergeInheritanceAndValidation(t *testing.T) {
	dir := t.TempDir()
	defDir := filepath.Join(dir, "profiles", "defaults")
	usrDir := filepath.Join(dir, "profiles", "user")
	if err := os.MkdirAll(defDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(usrDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile(filepath.Join(dir, "config.hjson"), `{
		enabled_profiles: ["demo"]
	}`)

	writeFile(filepath.Join(defDir, "demo.hjson"), `{
		name: "demo"
		match: { comm_regex: "^demo$" }
		meta: {
			summary: "Default summary"
			why: "Default rationale"
			tested_on: ["Host A"]
			caveats: ["Caveat 1"]
			risk: "medium"
		}
		general: { scheduler: "OTHER", nice: -10, affinity: "all" }
	}`)

	// User overrides summary, inherits why via "default", and supplies invalid risk & tested_on (graceful fallback).
	writeFile(filepath.Join(usrDir, "demo.hjson"), `{
		meta: {
			summary: "Custom user summary"
			why: "default"
			tested_on: "not-an-array"
			caveats: ["Custom caveat"]
			risk: "extreme"
		}
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Profiles) != 1 {
		t.Fatalf("expected 1 profile, got %d", len(cfg.Profiles))
	}
	p := cfg.Profiles[0]

	if p.Meta.Summary != "Custom user summary" {
		t.Fatalf("meta.summary = %q, want %q", p.Meta.Summary, "Custom user summary")
	}
	if p.Meta.Why != "Default rationale" {
		t.Fatalf("meta.why = %q, want inherited %q", p.Meta.Why, "Default rationale")
	}
	if len(p.Meta.TestedOn) != 1 || p.Meta.TestedOn[0] != "Host A" {
		t.Fatalf("meta.tested_on = %v, want fallback [Host A]", p.Meta.TestedOn)
	}
	if len(p.Meta.Caveats) != 1 || p.Meta.Caveats[0] != "Custom caveat" {
		t.Fatalf("meta.caveats = %v, want [Custom caveat]", p.Meta.Caveats)
	}
	if p.Meta.Risk != RiskMedium {
		t.Fatalf("meta.risk = %q, want fallback %q", p.Meta.Risk, RiskMedium)
	}
	if p.FieldSources["meta.summary"] != "user" || p.FieldSources["meta.why"] != "default" || p.FieldSources["meta.risk"] != "fallback" {
		t.Fatalf("unexpected meta FieldSources: %+v", p.FieldSources)
	}

	var fallbackFields []string
	for _, w := range cfg.Warnings {
		if w.Code == WarnInvalidValueFallback {
			fallbackFields = append(fallbackFields, w.Field)
		}
	}
	if len(fallbackFields) != 2 {
		t.Fatalf("expected 2 invalid_value_fallback warnings for meta.tested_on & meta.risk, got %v (all=%+v)", fallbackFields, cfg.Warnings)
	}

	// ProfileSummary falls back Description to meta.summary when description is omitted and preserves Risk.
	if len(cfg.AvailableProfiles) != 1 {
		t.Fatalf("expected 1 AvailableProfile, got %d", len(cfg.AvailableProfiles))
	}
	sum := cfg.AvailableProfiles[0]
	if sum.Description != "Custom user summary" {
		t.Fatalf("summary.Description = %q, want %q", sum.Description, "Custom user summary")
	}
	if sum.Risk != RiskMedium {
		t.Fatalf("summary.Risk = %q, want %q", sum.Risk, RiskMedium)
	}
}

func TestWaylandMode_OverlayInheritanceAndFallback(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["a", "b", "c", "d"]
	}`)
	// a: default omitted -> WaylandAuto (builtin)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "a.hjson"), `{
	  match: { comm_regex: "^a$" }
	  general: { scheduler: "OTHER", nice: -10 }
	}`)
	// b: defaults="yes", user="default" -> inherits "yes"
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "b.hjson"), `{
	  wayland: "yes"
	  match: { comm_regex: "^b$" }
	  general: { scheduler: "OTHER", nice: -10 }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "b.hjson"), `{
	  wayland: "default"
	}`)
	// c: defaults="auto", user=false (bool) -> normalized to "no"
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "c.hjson"), `{
	  wayland: "auto"
	  match: { comm_regex: "^c$" }
	  general: { scheduler: "OTHER", nice: -10 }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "c.hjson"), `{
	  wayland: false
	}`)
	// d: defaults="yes", user="maybe" -> invalid fallback warning, keeps "yes"
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "d.hjson"), `{
	  wayland: "yes"
	  match: { comm_regex: "^d$" }
	  general: { scheduler: "OTHER", nice: -10 }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "user", "d.hjson"), `{
	  wayland: "maybe"
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	byName := make(map[string]*Profile, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		byName[p.Name] = p
	}

	if byName["a"].EffectiveWayland() != WaylandAuto || byName["a"].FieldSources["wayland"] != "builtin" {
		t.Fatalf("profile a wayland = %q (src=%s), want auto/builtin", byName["a"].EffectiveWayland(), byName["a"].FieldSources["wayland"])
	}
	if byName["b"].EffectiveWayland() != WaylandYes || byName["b"].FieldSources["wayland"] != "default" {
		t.Fatalf("profile b wayland = %q (src=%s), want yes/default", byName["b"].EffectiveWayland(), byName["b"].FieldSources["wayland"])
	}
	if byName["c"].EffectiveWayland() != WaylandNo || byName["c"].FieldSources["wayland"] != "user" {
		t.Fatalf("profile c wayland = %q (src=%s), want no/user", byName["c"].EffectiveWayland(), byName["c"].FieldSources["wayland"])
	}
	if byName["d"].EffectiveWayland() != WaylandYes || byName["d"].FieldSources["wayland"] != "fallback" {
		t.Fatalf("profile d wayland = %q (src=%s), want yes/fallback", byName["d"].EffectiveWayland(), byName["d"].FieldSources["wayland"])
	}
	if !hasWarningCode(cfg.Warnings, WarnInvalidValueFallback) {
		t.Fatalf("expected invalid_value_fallback warning for d.wayland, got %+v", cfg.Warnings)
	}
}

func TestSchedOtherCompositorBoost_OptInAndNonRTBounds(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `{
	  enabled_profiles: ["xway-nice", "batch-bg"]
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "xway-nice.hjson"), `{
	  match: { comm_regex: "^xgame$" }
	  general: { scheduler: "OTHER", nice: -20, affinity: "all", compositor_boost: true }
	  power_plans: {
	    power-saver: { nice: -5, compositor_boost: false }
	  }
	}`)
	writeTestFile(t, filepath.Join(dir, "profiles", "defaults", "batch-bg.hjson"), `{
	  match: { comm_regex: "^bg$" }
	  general: { scheduler: "BATCH", nice: 10, affinity: "all", compositor_boost: true }
	}`)

	cfg, err := Load(filepath.Join(dir, "config.hjson"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var xgame, bg *Profile
	for _, p := range cfg.Profiles {
		if p.Name == "xway-nice" {
			xgame = p
		} else if p.Name == "batch-bg" {
			bg = p
		}
	}

	cBal := Resolve(cfg, xgame, EnvContext{PowerProfile: "balanced", CompositorStack: "wayland"})
	if !cBal.CompositorBoost || !cBal.NeedsCompositorBoost() || cBal.MaxBoostedRT() != 0 {
		t.Fatalf("expected opt-in SCHED_OTHER compositor boost in balanced, got %+v", cBal)
	}

	cPS := Resolve(cfg, xgame, EnvContext{PowerProfile: "power-saver", CompositorStack: "wayland"})
	if cPS.CompositorBoost || cPS.NeedsCompositorBoost() {
		t.Fatalf("expected power-saver compositor_boost=false to disable boost, got %+v", cPS)
	}

	// BATCH / IDLE must never trigger compositor boost even if compositor_boost: true is set.
	cBG := Resolve(cfg, bg, EnvContext{PowerProfile: "performance", CompositorStack: "wayland"})
	if cBG.CompositorBoost || cBG.NeedsCompositorBoost() {
		t.Fatalf("BATCH must never request compositor boost, got %+v", cBG)
	}
}
