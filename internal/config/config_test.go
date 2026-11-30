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

func loadSampleConfig(t *testing.T) *GlobalConfig {
	t.Helper()
	dir := t.TempDir()

	writeTestFile(t, filepath.Join(dir, "config.hjson"), `
	{
	  socket_path: /run/unfaird/control.sock
	  profiles_dir: profiles.d
	  compositor: {
	    enabled: true
	    scheduler: RR
	    step: 2
	    xwayland_step: 1
	    max_priority: 45
	  }
	  global_caps: [
	    {
	      when: {
	        power_profile: [
	          balanced
	          power-saver
	        ]
	      }
	      cap: {
	        scheduler: OTHER
	        nice: -20
	      }
	      force_affinity: all
	      reason: "No RT outside performance"
	    }
	  ]
	}
	`)

	writeTestFile(t, filepath.Join(dir, "profiles.d", "osu.hjson"), `
	{
	  name: osu-lazer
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
	  base: {
	    scheduler: OTHER
	    nice: -20
	    affinity: all
	  }
	  overrides: [
	    {
	      when: {
	        power_profile: ["performance"]
	      }
	      policy: {
	        scheduler: FIFO
	        priority: 1
	        affinity: p_cores_phys
	        compositor_boost: true
	      }
	      reason: "Performance RT mode"
	    }
	  ]
	}
	`)

	writeTestFile(t, filepath.Join(dir, "profiles.d", "vpn.hjson"), `
	{
	  name: vpn-sing-box
	  tags: ["vpn", "network"]
	  worker_mode: oneshot
	  match: {
	    comm_regex: "(?i)^sing-box$"
	  }
	  base: {
	    scheduler: OTHER
	    nice: -15
	    affinity: all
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

	writeTestFile(t, filepath.Join(dir, "profiles.d", "vpn-weak.hjson"), `
	{
	  name: vpn-weak-client
	  tags: ["vpn"]
	  worker_mode: oneshot
	  match: {
	    comm_regex: "^weakvpn$"
	  }
	  base: {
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

func TestResolveLiveHotSwapOsuPerformanceVsBalanced(t *testing.T) {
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

	// Balanced -> Global cap forces OTHER nice=-20 + affinity=all + compositor_boost=false.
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

	// Idle: sing-box stays at base nice -15.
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

func TestValidationRejectsUnsafeCompositorCap(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "config.hjson"), `
	{
	  compositor: {
	    max_priority: 50
	  }
	}
	`)
	if _, err := Load(filepath.Join(dir, "config.hjson")); err == nil {
		t.Fatal("expected error for compositor.max_priority >= 50 (IRQ threshold)")
	}
}

func TestRTTimeLimitParsing(t *testing.T) {
	cases := []struct {
		name    string
		hjson   string
		wantUS  uint64
		wantErr bool
	}{
		{name: "default_omitted", hjson: `{}`, wantUS: DefaultRTTimeLimitUS},
		{name: "duration_10s", hjson: `{ rt_time_limit: "10s" }`, wantUS: 10_000_000},
		{name: "duration_5000ms", hjson: `{ rt_time_limit: "5000ms" }`, wantUS: 5_000_000},
		{name: "integer_ms", hjson: `{ rt_time_limit: 10000 }`, wantUS: 10_000_000},
		{name: "zero_infinity", hjson: `{ rt_time_limit: 0 }`, wantUS: RTTimeLimitInfinity},
		{name: "string_infinity", hjson: `{ rt_time_limit: "infinity" }`, wantUS: RTTimeLimitInfinity},
		{name: "string_zero_infinity", hjson: `{ rt_time_limit: "0" }`, wantUS: RTTimeLimitInfinity},
		{name: "negative_ms_rejected", hjson: `{ rt_time_limit: -1 }`, wantErr: true},
		{name: "invalid_string_rejected", hjson: `{ rt_time_limit: "not-a-duration" }`, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.hjson")
			writeTestFile(t, path, tc.hjson)
			cfg, err := Load(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %s, got cfg=%+v", tc.hjson, cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load(%s): %v", tc.hjson, err)
			}
			if got := cfg.RTTimeLimitUS(); got != tc.wantUS {
				t.Fatalf("RTTimeLimitUS() = %d, want %d", got, tc.wantUS)
			}
		})
	}
}

func TestProtectedThreadsMinPriorityValidation(t *testing.T) {
	dir := t.TempDir()
	validPath := filepath.Join(dir, "valid.hjson")
	writeTestFile(t, validPath, `{
	  protected_threads: [
	    { scheduler: "BATCH" }
	    { scheduler: "FIFO", min_priority: 50 }
	    { scheduler: "RR", min_priority: 2 }
	    { scheduler: "FIFO", priority: 83 }
	  ]
	}`)
	cfg, err := Load(validPath)
	if err != nil {
		t.Fatalf("Load valid protected_threads: %v", err)
	}
	if len(cfg.ProtectedThreads) != 4 {
		t.Fatalf("got %d rules, want 4", len(cfg.ProtectedThreads))
	}
	if cfg.ProtectedThreads[1].MinPriority == nil || *cfg.ProtectedThreads[1].MinPriority != 50 {
		t.Fatalf("rule[1] = %+v, want FIFO min_priority=50", cfg.ProtectedThreads[1])
	}
	if cfg.ProtectedThreads[2].MinPriority == nil || *cfg.ProtectedThreads[2].MinPriority != 2 {
		t.Fatalf("rule[2] = %+v, want RR min_priority=2", cfg.ProtectedThreads[2])
	}
	if cfg.ProtectedThreads[3].Priority == nil || *cfg.ProtectedThreads[3].Priority != 83 {
		t.Fatalf("rule[3] = %+v, want exact FIFO priority=83", cfg.ProtectedThreads[3])
	}

	invalidCases := []struct {
		name  string
		hjson string
	}{
		{
			name:  "both_priority_and_min_priority",
			hjson: `{ protected_threads: [{ scheduler: "FIFO", priority: 83, min_priority: 50 }] }`,
		},
		{
			name:  "min_priority_on_non_rt",
			hjson: `{ protected_threads: [{ scheduler: "BATCH", min_priority: 2 }] }`,
		},
		{
			name:  "min_priority_out_of_range_low",
			hjson: `{ protected_threads: [{ scheduler: "RR", min_priority: 0 }] }`,
		},
		{
			name:  "min_priority_out_of_range_high",
			hjson: `{ protected_threads: [{ scheduler: "FIFO", min_priority: 100 }] }`,
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(dir, tc.name+".hjson")
			writeTestFile(t, p, tc.hjson)
			if _, err := Load(p); err == nil {
				t.Fatalf("expected error for %s", tc.hjson)
			}
		})
	}
}

func TestProfileRTDelayMSValidation(t *testing.T) {
	dir := t.TempDir()
	okPath := filepath.Join(dir, "ok.hjson")
	writeTestFile(t, okPath, `{
	  name: "osu"
	  rt_delay_ms: 5000
	  match: { comm_regex: "^osu!$" }
	  base: { scheduler: "OTHER", nice: -20 }
	}`)
	prof, err := LoadProfileFile(okPath)
	if err != nil {
		t.Fatalf("LoadProfileFile valid rt_delay_ms: %v", err)
	}
	if prof.RTDelayMS != 5000 {
		t.Fatalf("RTDelayMS = %d, want 5000", prof.RTDelayMS)
	}

	badPath := filepath.Join(dir, "bad.hjson")
	writeTestFile(t, badPath, `{
	  name: "osu"
	  rt_delay_ms: -100
	  match: { comm_regex: "^osu!$" }
	  base: { scheduler: "OTHER", nice: -20 }
	}`)
	if _, err := LoadProfileFile(badPath); err == nil {
		t.Fatal("expected error for negative rt_delay_ms")
	}
}
