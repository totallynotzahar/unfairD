package main

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/ananicy"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

func TestSampleConfigs_LoadAndResolvePolicies(t *testing.T) {
	cfgPath := filepath.Join("..", "..", "configs", "config.hjson")
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load sample config %s: %v", cfgPath, err)
	}
	if len(cfg.Warnings) != 0 {
		t.Fatalf("expected 0 warnings on shipped sample config, got %+v", cfg.Warnings)
	}
	if len(cfg.Profiles) != 5 {
		t.Fatalf("expected 5 sample profiles, got %d", len(cfg.Profiles))
	}
	if got := cfg.RTTimeLimitUS(); got != config.DefaultRTTimeLimitUS {
		t.Fatalf("sample config rt_time_limit = %d us, want %d us (10s)", got, config.DefaultRTTimeLimitUS)
	}
	if cfg.Compositor.Step != 2 || cfg.Compositor.XWaylandStep != 1 || cfg.Compositor.MaxPriority != 45 {
		t.Fatalf("sample config compositor = %+v, want step=2 xwayland_step=1 max_priority=45", cfg.Compositor)
	}
	if !cfg.Sensors.PowerProfiles.IsEnabled() {
		t.Fatal("sample config sensors.power_profiles.enabled should be true")
	}

	findProf := func(proc config.ProcessIdentity) *config.Profile {
		t.Helper()
		p := cfg.MatchProcessWithSelfPID(proc, 99999)
		if p == nil {
			t.Fatalf("expected profile match for %+v", proc)
		}
		return p
	}

	osu := findProf(config.ProcessIdentity{PID: 10, Comm: "osu!", Exe: "/opt/osu/osu!"})
	sunshine := findProf(config.ProcessIdentity{PID: 11, Comm: "sunshine", Exe: "/usr/bin/sunshine"})
	mc := findProf(config.ProcessIdentity{PID: 12, Comm: "java", Cmdline: "java -Xmx4G net.minecraft.client.main.Main"})
	vpn := findProf(config.ProcessIdentity{PID: 13, Comm: "sing-box", Exe: "/usr/bin/sing-box"})
	moonlight := findProf(config.ProcessIdentity{PID: 14, Comm: "moonlight-qt", Exe: "/usr/bin/moonlight-qt"})

	// Per-profile protected_threads and Model 2A thread_rules live inside osu.hjson.
	if len(osu.ProtectedThreads) != 3 ||
		osu.ProtectedThreads[0].Match.Scheduler != config.SchedFIFO || osu.ProtectedThreads[0].Match.MinPriority == nil || *osu.ProtectedThreads[0].Match.MinPriority != 50 ||
		osu.ProtectedThreads[1].Match.Scheduler != config.SchedRR || osu.ProtectedThreads[1].Match.MinPriority == nil || *osu.ProtectedThreads[1].Match.MinPriority != 2 ||
		osu.ProtectedThreads[2].Match.Scheduler != config.SchedBatch {
		t.Fatalf("osu protected_threads = %+v, want FIFO>=50 + RR>=2 + BATCH", osu.ProtectedThreads)
	}
	if len(osu.ThreadRules) != 3 || osu.ThreadRules[0].Name != "input" || osu.ThreadRules[1].Name != "gameplay" || osu.ThreadRules[2].Name != "gc" {
		t.Fatalf("osu thread_rules = %+v, want [input, gameplay, gc]", osu.ThreadRules)
	}

	powerSaver := config.EnvContext{PowerProfile: "power-saver", CompositorStack: "wayland"}
	balanced := config.EnvContext{PowerProfile: "balanced", CompositorStack: "wayland"}
	perf := config.EnvContext{PowerProfile: "performance", CompositorStack: "wayland"}
	perfGaming := config.EnvContext{
		PowerProfile:    "performance",
		CompositorStack: "wayland",
		ActiveTags:      map[string]struct{}{"game": {}, "streaming": {}},
	}

	// osu! (Model 2A with Input > Gameplay RT ladder):
	//   - background baseline: OTHER 0 (power-saver), OTHER -5 (balanced/performance)
	//   - thread_rules[input]: OTHER -5 (power-saver), OTHER -20 (balanced), FIFO 2 p_cores_phys comp_boost=true (performance)
	//   - thread_rules[gameplay]: OTHER -5 (power-saver), OTHER -20 (balanced), FIFO 1 p_cores_phys comp_boost=true (performance)
	//   - thread_rules[gc]: OTHER -5 (power-saver), OTHER -15 all (balanced/performance; NEVER RT)
	if osu.RTDelayMS != 5000 {
		t.Fatalf("osu rt_delay_ms = %d, want 5000", osu.RTDelayMS)
	}
	c := config.Resolve(cfg, osu, powerSaver)
	if c.Scheduler != config.SchedOther || c.Nice != 0 || c.Affinity != topology.RoleAll || c.HasRT() {
		t.Fatalf("osu power-saver = %+v", c)
	}
	if c.ThreadRules[0].Policy.NiceValue() != -5 || c.ThreadRules[1].Policy.NiceValue() != -5 || c.ThreadRules[2].Policy.NiceValue() != -5 {
		t.Fatalf("osu power-saver thread_rules = %+v", c.ThreadRules)
	}
	c = config.Resolve(cfg, osu, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll || c.HasRT() {
		t.Fatalf("osu balanced = %+v", c)
	}
	if c.ThreadRules[0].Policy.Scheduler != config.SchedOther || c.ThreadRules[0].Policy.NiceValue() != -20 ||
		c.ThreadRules[1].Policy.Scheduler != config.SchedOther || c.ThreadRules[1].Policy.NiceValue() != -20 ||
		c.ThreadRules[2].Policy.Scheduler != config.SchedOther || c.ThreadRules[2].Policy.NiceValue() != -15 {
		t.Fatalf("osu balanced thread_rules = %+v", c.ThreadRules)
	}
	c = config.Resolve(cfg, osu, perf)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll {
		t.Fatalf("osu performance baseline = %+v, want OTHER -5 all", c)
	}
	if !c.HasRT() || c.MaxRT() != 2 || c.MaxBoostedRT() != 2 || !c.HasPinnedAffinity() {
		t.Fatalf("osu performance contract RT metrics = %+v, want HasRT=true MaxRT=2 MaxBoostedRT=2 Pinned=true", c)
	}
	inputPol := c.ThreadRules[0].Policy
	gameplayPol := c.ThreadRules[1].Policy
	gcPol := c.ThreadRules[2].Policy
	if inputPol.Scheduler != config.SchedFIFO || inputPol.Priority != 2 || inputPol.Affinity != topology.RolePCoresPhys || inputPol.CompositorBoost == nil || !*inputPol.CompositorBoost {
		t.Fatalf("osu performance input rule = %+v, want FIFO 2 p_cores_phys comp_boost=true", inputPol)
	}
	if gameplayPol.Scheduler != config.SchedFIFO || gameplayPol.Priority != 1 || gameplayPol.Affinity != topology.RolePCoresPhys || gameplayPol.CompositorBoost == nil || !*gameplayPol.CompositorBoost {
		t.Fatalf("osu performance gameplay rule = %+v, want FIFO 1 p_cores_phys comp_boost=true", gameplayPol)
	}
	if gcPol.Scheduler != config.SchedOther || gcPol.NiceValue() != -15 || gcPol.Affinity != topology.RoleAll {
		t.Fatalf("osu performance gc rule = %+v, want OTHER -15 all (no RT)", gcPol)
	}

	// sunshine: balanced -> OTHER -20 all; performance -> FIFO 3 all comp_boost=true (> osu! Input FIFO 2 & Gameplay FIFO 1)
	c = config.Resolve(cfg, sunshine, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -20 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("sunshine balanced = %+v", c)
	}
	c = config.Resolve(cfg, sunshine, perf)
	if c.Scheduler != config.SchedFIFO || c.Priority != 3 || c.Affinity != topology.RoleAll || !c.CompositorBoost {
		t.Fatalf("sunshine performance = %+v", c)
	}

	// minecraft: OTHER -15 all in both balanced and performance, OTHER -5 in power-saver
	for _, env := range []config.EnvContext{balanced, perf} {
		c = config.Resolve(cfg, mc, env)
		if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll || c.CompositorBoost {
			t.Fatalf("minecraft (%s) = %+v", env.PowerProfile, c)
		}
	}
	c = config.Resolve(cfg, mc, powerSaver)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll {
		t.Fatalf("minecraft power-saver = %+v", c)
	}

	// vpn: oneshot, OTHER -15 all idle; capped to OTHER -10 when game/streaming active
	if vpn.WorkerMode != config.WorkerOneshot {
		t.Fatalf("vpn worker_mode = %q, want oneshot", vpn.WorkerMode)
	}
	c = config.Resolve(cfg, vpn, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn idle = %+v", c)
	}
	c = config.Resolve(cfg, vpn, perfGaming)
	if c.Scheduler != config.SchedOther || c.Nice != -10 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn while gaming/streaming = %+v", c)
	}

	// moonlight: OTHER -15 all
	c = config.Resolve(cfg, moonlight, perf)
	if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("moonlight = %+v", c)
	}

	// ananicy override plan covers compositor + all 5 enabled sample profiles.
	planned := ananicy.Plan(cfg)
	if len(planned) != 6 {
		t.Fatalf("expected 6 planned ananicy override files (compositor + 5 profiles), got %d: %+v", len(planned), planned)
	}
	byFile := make(map[string]ananicy.RuleFile, len(planned))
	for _, rf := range planned {
		byFile[rf.Filename] = rf
	}
	if !slices.Equal(byFile["99-unfaird-osu.rules"].Names, []string{"osu!", "osu!.exe"}) {
		t.Fatalf("osu ananicy names = %v, want [osu! osu!.exe]", byFile["99-unfaird-osu.rules"].Names)
	}
	if !slices.Equal(byFile["99-unfaird-vpn.rules"].Names, []string{"sing-box", "xray"}) {
		t.Fatalf("vpn ananicy names = %v, want [sing-box xray]", byFile["99-unfaird-vpn.rules"].Names)
	}
	if len(byFile["99-unfaird-compositor.rules"].Names) != len(ananicy.CompositorNames) {
		t.Fatalf("compositor ananicy names = %v", byFile["99-unfaird-compositor.rules"].Names)
	}
}
