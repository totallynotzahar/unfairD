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
	if len(cfg.Profiles) != 6 {
		t.Fatalf("expected 6 sample profiles, got %d", len(cfg.Profiles))
	}
	for _, p := range cfg.Profiles {
		if p.Meta.Summary == "" || p.Meta.Why == "" || p.Meta.Risk == "" {
			t.Fatalf("sample profile %q missing required meta fields (summary/why/risk): %+v", p.Name, p.Meta)
		}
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
	csgo := findProf(config.ProcessIdentity{PID: 15, Comm: "csgo_linux64", Exe: "/home/user/.local/share/Steam/steamapps/common/csgo legacy/csgo_linux64"})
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
	if osu.RTDelayMS != 5000 || osu.EffectiveWayland() != config.WaylandAuto {
		t.Fatalf("osu rt_delay_ms=%d wayland=%q, want 5000 / auto", osu.RTDelayMS, osu.EffectiveWayland())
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

	// csgo (Model 2A hybrid GL-only RT + OTHER -20 baseline under scx_lavd):
	//   - baseline: OTHER -5 (power-saver), OTHER -15 all (balanced), OTHER -20 all (performance)
	//   - thread_rules[gl_driver]: OTHER -5 (power-saver), OTHER -20 all (balanced), FIFO 1 p_cores_phys comp_boost=true (performance)
	//   - thread_rules[shaders] & [background]: OTHER 0 all across all power plans
	if csgo.EffectiveWayland() != config.WaylandNo {
		t.Fatalf("csgo wayland = %q, want %q", csgo.EffectiveWayland(), config.WaylandNo)
	}
	if len(csgo.ThreadRules) != 3 || csgo.ThreadRules[0].Name != "gl_driver" || csgo.ThreadRules[1].Name != "shaders" || csgo.ThreadRules[2].Name != "background" {
		t.Fatalf("csgo thread_rules = %+v, want [gl_driver, shaders, background]", csgo.ThreadRules)
	}
	c = config.Resolve(cfg, csgo, powerSaver)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.HasRT() || c.NeedsCompositorBoost() {
		t.Fatalf("csgo power-saver = %+v, want OTHER -5 with no compositor boost", c)
	}
	c = config.Resolve(cfg, csgo, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll || c.HasRT() || !c.NeedsCompositorBoost() || c.MaxBoostedRT() != 0 {
		t.Fatalf("csgo balanced = %+v, want OTHER -15 with opt-in non-RT compositor boost", c)
	}
	c = config.Resolve(cfg, csgo, perf)
	if c.Scheduler != config.SchedOther || c.Nice != -20 || c.Affinity != topology.RoleAll {
		t.Fatalf("csgo performance baseline = %+v, want OTHER -20 all", c)
	}
	if !c.HasRT() || c.MaxRT() != 1 || c.MaxBoostedRT() != 1 || !c.HasPinnedAffinity() {
		t.Fatalf("csgo performance contract RT metrics = %+v, want HasRT=true MaxRT=1 MaxBoostedRT=1 Pinned=true", c)
	}
	if c.ThreadRules[0].Policy.Scheduler != config.SchedFIFO || c.ThreadRules[0].Policy.Priority != 1 ||
		c.ThreadRules[0].Policy.Affinity != topology.RolePCoresPhys ||
		c.ThreadRules[1].Policy.Scheduler != config.SchedOther || c.ThreadRules[1].Policy.NiceValue() != 0 || c.ThreadRules[1].Policy.Affinity != topology.RoleAll ||
		c.ThreadRules[2].Policy.Scheduler != config.SchedOther || c.ThreadRules[2].Policy.NiceValue() != 0 || c.ThreadRules[2].Policy.Affinity != topology.RoleAll {
		t.Fatalf("csgo performance thread_rules = %+v", c.ThreadRules)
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

	// Verify orthogonal network_sensitive tagging across shipped games.
	if slices.Contains(osu.Tags, "network_sensitive") {
		t.Fatalf("osu tags = %v, should remain offline (no network_sensitive)", osu.Tags)
	}
	if !slices.Contains(mc.Tags, "game") || !slices.Contains(mc.Tags, "network_sensitive") {
		t.Fatalf("minecraft tags = %v, want [game, network_sensitive]", mc.Tags)
	}
	if !slices.Contains(csgo.Tags, "game") || !slices.Contains(csgo.Tags, "network_sensitive") {
		t.Fatalf("csgo tags = %v, want game + network_sensitive", csgo.Tags)
	}

	// vpn: oneshot, OTHER -15 all idle (-5 in power-saver);
	//   - offline game/streaming only (no network_sensitive) -> capped to OTHER -10 (-5 in power-saver)
	//   - network_sensitive active (e.g. minecraft/csgo, alone or alongside osu!/streaming) -> boosted to OTHER -18
	//   - power-saver always caps VPN to -5 even when network_sensitive is active
	//   - sensors.power_profiles.enabled=false still boosts to -18 when network_sensitive is active
	if vpn.WorkerMode != config.WorkerOneshot {
		t.Fatalf("vpn worker_mode = %q, want oneshot", vpn.WorkerMode)
	}
	c = config.Resolve(cfg, vpn, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll || c.HasRT() {
		t.Fatalf("vpn idle (balanced) = %+v, want OTHER -15 all", c)
	}
	c = config.Resolve(cfg, vpn, perf)
	if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn idle (performance) = %+v, want OTHER -15 all", c)
	}
	c = config.Resolve(cfg, vpn, powerSaver)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn idle (power-saver) = %+v, want OTHER -5 all", c)
	}
	c = config.Resolve(cfg, vpn, perfGaming)
	if c.Scheduler != config.SchedOther || c.Nice != -10 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn while offline gaming/streaming = %+v, want OTHER -10 all", c)
	}
	powerSaverOfflineGame := config.EnvContext{
		PowerProfile:    "power-saver",
		CompositorStack: "wayland",
		ActiveTags:      map[string]struct{}{"game": {}, "rt_sensitive": {}},
	}
	c = config.Resolve(cfg, vpn, powerSaverOfflineGame)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn while offline game in power-saver = %+v, want OTHER -5 all", c)
	}

	netTags := map[string]struct{}{"game": {}, "network_sensitive": {}}
	for _, plan := range []string{"balanced", "performance"} {
		env := config.EnvContext{PowerProfile: plan, CompositorStack: "wayland", ActiveTags: netTags}
		c = config.Resolve(cfg, vpn, env)
		if c.Scheduler != config.SchedOther || c.Nice != -18 || c.Affinity != topology.RoleAll || c.HasRT() || c.CompositorBoost {
			t.Fatalf("vpn while network_sensitive (%s) = %+v, want OTHER -18 all (no RT/comp_boost)", plan, c)
		}
	}
	mixedTags := map[string]struct{}{"game": {}, "streaming": {}, "rt_sensitive": {}, "network_sensitive": {}}
	c = config.Resolve(cfg, vpn, config.EnvContext{PowerProfile: "performance", CompositorStack: "wayland", ActiveTags: mixedTags})
	if c.Scheduler != config.SchedOther || c.Nice != -18 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn while mixed osu+csgo+streaming = %+v, want OTHER -18 all (network_sensitive wins)", c)
	}
	c = config.Resolve(cfg, vpn, config.EnvContext{PowerProfile: "power-saver", CompositorStack: "wayland", ActiveTags: netTags})
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn while network_sensitive in power-saver = %+v, want OTHER -5 all (capped on battery)", c)
	}
	cfgNoPPD := *cfg
	disabled := false
	cfgNoPPD.Sensors.PowerProfiles.Enabled = &disabled
	c = config.Resolve(&cfgNoPPD, vpn, config.EnvContext{PowerProfile: "power-saver", CompositorStack: "wayland", ActiveTags: netTags})
	if c.Scheduler != config.SchedOther || c.Nice != -18 || c.Affinity != topology.RoleAll {
		t.Fatalf("vpn while network_sensitive with power_profiles disabled = %+v, want OTHER -18 all", c)
	}

	// moonlight: OTHER -15 all
	c = config.Resolve(cfg, moonlight, perf)
	if c.Scheduler != config.SchedOther || c.Nice != -15 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("moonlight = %+v", c)
	}

	// ananicy override plan covers compositor + all 6 enabled sample profiles.
	planned := ananicy.Plan(cfg)
	if len(planned) != 7 {
		t.Fatalf("expected 7 planned ananicy override files (compositor + 6 profiles), got %d: %+v", len(planned), planned)
	}
	byFile := make(map[string]ananicy.RuleFile, len(planned))
	for _, rf := range planned {
		byFile[rf.Filename] = rf
	}
	if !slices.Equal(byFile["99-unfaird-csgo.rules"].Names, []string{"csgo_linux64"}) {
		t.Fatalf("csgo ananicy names = %v, want [csgo_linux64]", byFile["99-unfaird-csgo.rules"].Names)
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
