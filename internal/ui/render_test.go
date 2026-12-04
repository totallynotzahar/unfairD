package ui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
	"github.com/totallynotzahar/unfairD/internal/doctor"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/topology"
	"github.com/totallynotzahar/unfairD/internal/worker"
)

func TestRenderStatusAndInspectNoColor(t *testing.T) {
	st := dispatcher.DaemonStatus{
		PowerProfile:         "performance",
		PowerProfilesEnabled: true,
		CompositorStack:      "wayland",
		Compositor: compositor.State{
			Boosted:         true,
			CurrentMaxRT:    1,
			CompositorPrio:  3,
			XWaylandPrio:    2,
			BoostedTIDCount: 6,
		},
		ActiveTags:  []string{"game", "rt_sensitive"},
		ResyncCount: 1,
		Managed: []worker.Status{
			{
				PID:      1234,
				Identity: config.ProcessIdentity{PID: 1234, Comm: "osu!"},
				Contract: config.Contract{
					ProfileName: "osu",
					Scheduler:   config.SchedOther,
					Nice:        -5,
					Affinity:    topology.RoleAll,
					WorkerMode:  config.WorkerRolling,
					ThreadRules: []config.ThreadRule{
						{
							Name:   "critical",
							Action: config.ThreadActionApply,
							Policy: &config.Policy{Scheduler: config.SchedFIFO, Priority: 1, Affinity: topology.RolePCoresPhys},
						},
					},
				},
				LastResult: enforcer.ApplyResult{
					TotalThreads:     58,
					UpdatedThreads:   0,
					SkippedProtected: 4,
					Groups: []enforcer.ThreadGroupStat{
						{Name: "critical", Kind: "rule", Action: "apply", Policy: "FIFO prio=1 affinity=p_cores_phys", Count: 11},
						{Name: "gc", Kind: "rule", Action: "apply", Policy: "OTHER nice=-15 affinity=all", Count: 3},
						{Name: "default", Kind: "default", Action: "apply", Policy: "OTHER nice=-5 affinity=all", Count: 40},
						{Name: "rt_audio_fifo", Kind: "protected", Action: "protect", Policy: "native", Count: 1},
					},
				},
			},
		},
	}

	var buf bytes.Buffer
	RenderStatus(&buf, st, "0.1.0", Options{Color: false, Width: 96})
	out := buf.String()

	for _, want := range []string{
		"unfairD 0.1.0",
		"PERFORMANCE",
		"BOOSTED (maxRT=1",
		"MANAGED PROCESSES (1)",
		"osu!",
		"[RULE]",
		"critical",
		"FIFO prio=1 affinity=p_cores_phys",
		"[PROT]",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("RenderStatus output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("expected no ANSI escape sequences with Color=false:\n%s", out)
	}

	// RenderInspect with live threads table
	buf.Reset()
	insp := dispatcher.InspectResult{
		PID:         1234,
		Identity:    config.ProcessIdentity{PID: 1234, Comm: "osu!", Exe: "/opt/osu/osu!"},
		Matched:     true,
		ProfileName: "osu",
		Managed:     true,
		Contract:    &st.Managed[0].Contract,
		Worker:      &st.Managed[0],
		Threads: []enforcer.ThreadInspection{
			{TID: 1234, Comm: "osu!", IsMain: true, CurrentSched: config.SchedFIFO, CurrentPrio: 1, CurrentCPUs: []int{0, 2, 4, 6}, Group: "critical", GroupKind: "rule", Action: "apply", TargetPolicy: "FIFO prio=1 affinity=p_cores_phys"},
			{TID: 1240, Comm: "data-loop.0", CurrentSched: config.SchedFIFO, CurrentPrio: 83, CurrentCPUs: []int{0, 1, 2, 3}, Group: "rt_audio_fifo", GroupKind: "protected", Action: "protect", TargetPolicy: "native (protected)"},
		},
	}
	RenderInspect(&buf, insp, Options{Color: true, Width: 96})
	inspOut := buf.String()
	for _, want := range []string{"PROCESS INSPECTION", "LIVE THREADS (2)", "data-loop.0", "rt_audio_fifo"} {
		if !strings.Contains(inspOut, want) {
			t.Fatalf("RenderInspect output missing %q:\n%s", want, inspOut)
		}
	}
}

func TestRenderGamemodeWarnings(t *testing.T) {
	pw := config.ProcessWarning{
		Code:    config.WarnGamemodeDetected,
		Source:  "maps: libgamemodeauto.so.0.0.0",
		Message: "gamemoded detected — please remove gamemoderun from launch options",
	}
	contract := config.Contract{
		ProfileName: "csgo",
		Scheduler:   config.SchedOther,
		Nice:        -20,
		Affinity:    topology.RoleAll,
		WorkerMode:  config.WorkerRolling,
	}

	// RenderStatus (used by unfaird watch and unfaird status)
	var buf bytes.Buffer
	st := dispatcher.DaemonStatus{
		PowerProfile:         "performance",
		PowerProfilesEnabled: true,
		CompositorStack:      "wayland",
		Managed: []worker.Status{
			{
				PID:      4242,
				Identity: config.ProcessIdentity{PID: 4242, Comm: "csgo_linux64"},
				Contract: contract,
				Warnings: []config.ProcessWarning{pw},
			},
		},
	}
	RenderStatus(&buf, st, "0.1.0", Options{Color: false, Width: 96})
	for _, want := range []string{"[!gamemoded]", "WARN: gamemoded detected"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("RenderStatus missing %q:\n%s", want, buf.String())
		}
	}

	// RenderInspect (used by unfaird inspect and unfaird watch --pid)
	buf.Reset()
	RenderInspect(&buf, dispatcher.InspectResult{
		PID:         4242,
		Identity:    config.ProcessIdentity{PID: 4242, Comm: "csgo_linux64"},
		Matched:     true,
		ProfileName: "csgo",
		Managed:     true,
		Contract:    &contract,
		Warnings:    []config.ProcessWarning{pw},
	}, Options{Color: false, Width: 96})
	for _, want := range []string{"WARN: gamemoded detected", "libgamemodeauto.so.0.0.0"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("RenderInspect missing %q:\n%s", want, buf.String())
		}
	}

	// RenderDryRun
	buf.Reset()
	RenderDryRun(&buf, "/etc/unfaird/config.hjson", 1, dispatcher.DryRunReport{
		PowerProfile:         "performance",
		PowerProfilesEnabled: true,
		CompositorStack:      "wayland",
		Entries: []dispatcher.DryRunEntry{
			{
				PID:      4242,
				Identity: config.ProcessIdentity{PID: 4242, Comm: "csgo_linux64"},
				Contract: contract,
				Warnings: []config.ProcessWarning{pw},
			},
		},
	}, Options{Color: false, Width: 96})
	for _, want := range []string{"[!gamemoded]", "WARN: gamemoded detected"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("RenderDryRun missing %q:\n%s", want, buf.String())
		}
	}
}

func TestRenderPausedStatusMetaAndDoctor(t *testing.T) {
	var buf bytes.Buffer

	// Paused status
	RenderStatus(&buf, dispatcher.DaemonStatus{
		Paused:               true,
		PowerProfile:         "performance",
		PowerProfilesEnabled: true,
		CompositorStack:      "wayland",
	}, "0.1.0", Options{Color: false, Width: 96})
	for _, want := range []string{"PAUSED", "unfaird resume", "all managed scheduling tweaks have been reverted"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("RenderStatus paused missing %q:\n%s", want, buf.String())
		}
	}

	// ProfileShow with meta
	buf.Reset()
	RenderProfileShow(&buf, &config.Profile{
		Name:       "osu",
		WorkerMode: config.WorkerRolling,
		Meta: config.ProfileMeta{
			Summary:  "Isolates osu! critical threads.",
			Why:      "Avoids background contention.",
			TestedOn: []string{"ASUS Vivobook S 16"},
			Caveats:  []string{"Requires performance plan for RT."},
			Risk:     config.RiskMedium,
		},
		General: config.Policy{Scheduler: config.SchedOther, Affinity: topology.RoleAll},
	}, Options{Color: false, Width: 96})
	for _, want := range []string{"PROFILE METADATA", "medium", "Isolates osu!", "ASUS Vivobook S 16", "Requires performance plan"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("RenderProfileShow meta missing %q:\n%s", want, buf.String())
		}
	}

	// RenderDoctor
	buf.Reset()
	RenderDoctor(&buf, doctor.Report{
		Version:    "0.1.0",
		ConfigPath: "/etc/unfaird/config.hjson",
		SocketPath: "/run/unfaird/control.sock",
		Checks: []doctor.Check{
			{ID: "kernel", Name: "Kernel & RT Throttle", Status: doctor.StatusOK, Summary: "6.12.5-cachyos"},
			{ID: "ananicy", Name: "ananicy-cpp Coexistence", Status: doctor.StatusWarn, Summary: "out of sync", Hint: "sudo unfaird ananicy sync"},
		},
		Summary: doctor.Summary{OK: 1, Warn: 1, Overall: doctor.StatusWarn},
	}, Options{Color: false, Width: 96})
	for _, want := range []string{"DOCTOR (READ-ONLY)", "[OK]", "[WARN]", "6.12.5-cachyos", "sudo unfaird ananicy sync", "ok: 1"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("RenderDoctor missing %q:\n%s", want, buf.String())
		}
	}
}

func TestRenderStatusCompositorAndXWaylandModes(t *testing.T) {
	var buf bytes.Buffer

	// 1. Native Wayland RT boost: Wayland boosted, XWayland explicitly OFF (untouched).
	RenderStatus(&buf, dispatcher.DaemonStatus{
		PowerProfile:         "performance",
		PowerProfilesEnabled: true,
		CompositorStack:      "wayland",
		Compositor: compositor.State{
			Enabled:            true,
			Boosted:            true,
			XWaylandBoosted:    false,
			Stack:              compositor.StackWayland,
			Scheduler:          config.SchedRR,
			CurrentMaxRT:       3,
			CompositorPrio:     5,
			CompositorTIDCount: 3,
			BoostedTIDCount:    3,
		},
	}, "0.1.0", Options{Color: false, Width: 96})
	for _, want := range []string{"Compositor:", "BOOSTED (maxRT=3 → RR 5, 3 TIDs)", "XWayland:", "OFF (untouched"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("Wayland-only status missing %q:\n%s", want, buf.String())
		}
	}

	// 2. Non-RT SCHED_OTHER XWayland game boost: Wayland RR 2 + XWayland RR 1.
	buf.Reset()
	RenderStatus(&buf, dispatcher.DaemonStatus{
		PowerProfile:         "balanced",
		PowerProfilesEnabled: true,
		CompositorStack:      "wayland",
		Compositor: compositor.State{
			Enabled:            true,
			Boosted:            true,
			XWaylandBoosted:    true,
			Stack:              compositor.StackWayland,
			Scheduler:          config.SchedRR,
			CurrentMaxRT:       0,
			CompositorPrio:     2,
			XWaylandPrio:       1,
			CompositorTIDCount: 3,
			XWaylandTIDCount:   2,
			BoostedTIDCount:    5,
		},
	}, "0.1.0", Options{Color: false, Width: 96})
	for _, want := range []string{"BOOSTED (non-RT → RR 2, 3 TIDs)", "XWayland:", "BOOSTED (RR 1, 2 TIDs)"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("non-RT XWayland status missing %q:\n%s", want, buf.String())
		}
	}
}
