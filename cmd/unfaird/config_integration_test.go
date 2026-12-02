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

	// Per-profile native thread protection lives inside each profile now.
	if len(osu.Threads) != 3 ||
		osu.Threads[0].Match.Scheduler != config.SchedFIFO || osu.Threads[0].Match.MinPriority == nil || *osu.Threads[0].Match.MinPriority != 50 ||
		osu.Threads[1].Match.Scheduler != config.SchedRR || osu.Threads[1].Match.MinPriority == nil || *osu.Threads[1].Match.MinPriority != 2 ||
		osu.Threads[2].Match.Scheduler != config.SchedBatch {
		t.Fatalf("osu per-profile threads = %+v, want FIFO>=50 + RR>=2 + BATCH (native protect)", osu.Threads)
	}

	powerSaver := config.EnvContext{PowerProfile: "power-saver", CompositorStack: "wayland"}
	balanced := config.EnvContext{PowerProfile: "balanced", CompositorStack: "wayland"}
	perf := config.EnvContext{PowerProfile: "performance", CompositorStack: "wayland"}
	perfGaming := config.EnvContext{
		PowerProfile:    "performance",
		CompositorStack: "wayland",
		ActiveTags:      map[string]struct{}{"game": {}, "streaming": {}},
	}

	// osu!: rt_delay_ms=5000; power-saver -> OTHER -5 all; balanced -> OTHER -20 all; performance -> FIFO 1 p_cores_phys comp_boost=true
	if osu.RTDelayMS != 5000 {
		t.Fatalf("osu rt_delay_ms = %d, want 5000", osu.RTDelayMS)
	}
	c := config.Resolve(cfg, osu, powerSaver)
	if c.Scheduler != config.SchedOther || c.Nice != -5 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("osu power-saver = %+v", c)
	}
	c = config.Resolve(cfg, osu, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -20 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("osu balanced = %+v", c)
	}
	c = config.Resolve(cfg, osu, perf)
	if c.Scheduler != config.SchedFIFO || c.Priority != 1 || c.Affinity != topology.RolePCoresPhys || !c.CompositorBoost {
		t.Fatalf("osu performance = %+v", c)
	}

	// sunshine: balanced -> OTHER -20 all; performance -> FIFO 2 all comp_boost=true (> osu! FIFO 1)
	c = config.Resolve(cfg, sunshine, balanced)
	if c.Scheduler != config.SchedOther || c.Nice != -20 || c.Affinity != topology.RoleAll || c.CompositorBoost {
		t.Fatalf("sunshine balanced = %+v", c)
	}
	c = config.Resolve(cfg, sunshine, perf)
	if c.Scheduler != config.SchedFIFO || c.Priority != 2 || c.Affinity != topology.RoleAll || !c.CompositorBoost {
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
