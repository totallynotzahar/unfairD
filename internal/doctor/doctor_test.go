package doctor

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/totallynotzahar/unfairD/internal/ananicy"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

type fakeProc struct {
	procs    []config.ProcessIdentity
	gamemode map[int]procfs.GamemodeDetection
}

func (f *fakeProc) ReadProcess(pid int) (config.ProcessIdentity, error) {
	for _, p := range f.procs {
		if p.PID == pid {
			return p, nil
		}
	}
	return config.ProcessIdentity{}, os.ErrNotExist
}

func (f *fakeProc) ListProcesses() ([]config.ProcessIdentity, error) { return f.procs, nil }
func (f *fakeProc) ListThreads(int) ([]int, error)                   { return nil, nil }
func (f *fakeProc) ReadThreadStat(int, int) (procfs.ThreadStat, error) {
	return procfs.ThreadStat{}, os.ErrNotExist
}
func (f *fakeProc) ListThreadStats(int) ([]procfs.ThreadStat, error) { return nil, nil }
func (f *fakeProc) DetectGamemode(pid int) (procfs.GamemodeDetection, error) {
	return f.gamemode[pid], nil
}

func findCheck(t *testing.T, rep Report, id string) Check {
	t.Helper()
	for _, c := range rep.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("check %q not found in report: %+v", id, rep.Checks)
	return Check{}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDoctor_HealthyEnvironment(t *testing.T) {
	root := t.TempDir()
	procRoot := filepath.Join(root, "proc")
	sysRoot := filepath.Join(root, "sys")
	cfgDir := filepath.Join(root, "etc", "unfaird")
	ananicyDir := filepath.Join(root, "etc", "ananicy.d")
	osRel := filepath.Join(root, "etc", "os-release")
	sockPath := filepath.Join(root, "control.sock")

	writeFile(t, filepath.Join(procRoot, "sys", "kernel", "osrelease"), "6.12.5-cachyos\n")
	writeFile(t, filepath.Join(procRoot, "sys", "kernel", "sched_rt_runtime_us"), "950000\n")
	writeFile(t, filepath.Join(procRoot, "sys", "kernel", "sched_rt_period_us"), "1000000\n")
	writeFile(t, osRel, "PRETTY_NAME=\"CachyOS Linux\"\n")
	writeFile(t, filepath.Join(sysRoot, "kernel", "sched_ext", "state"), "enabled\n")
	writeFile(t, filepath.Join(sysRoot, "kernel", "sched_ext", "root", "ops"), "lavd\n")

	// Live daemon PID 50 with all 5 required capability bits set.
	allCaps := uint64(1)<<capDacReadSearch | uint64(1)<<capNetAdmin | uint64(1)<<capSysPtrace | uint64(1)<<capSysNice | uint64(1)<<capSysResource
	writeFile(t, filepath.Join(procRoot, "50", "status"), fmt.Sprintf("Name:\tunfaird\nCapEff:\t%016x\n", allCaps))

	// Valid config + synced ananicy rules dir.
	cfgPath := filepath.Join(cfgDir, "config.hjson")
	writeFile(t, cfgPath, fmt.Sprintf(`{
		socket_path: %q
		enabled_profiles: ["osu"]
		ananicy: { enabled: true, rules_dir: %q }
	}`, sockPath, ananicyDir))
	writeFile(t, filepath.Join(cfgDir, "profiles", "defaults", "osu.hjson"), `{
		name: "osu"
		match: { comm_regex: "^osu!$" }
		general: { scheduler: "OTHER", nice: -10, affinity: "all" }
	}`)

	if err := os.MkdirAll(ananicyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	loadedCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if _, err := ananicy.Sync(loadedCfg, ananicy.SyncOptions{RulesDir: ananicyDir, NoReload: true}); err != nil {
		t.Fatalf("ananicy.Sync: %v", err)
	}

	// Real Unix socket with 0660 perms.
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatal(err)
	}

	fp := &fakeProc{
		procs: []config.ProcessIdentity{
			{PID: 50, Comm: "unfaird", Cmdline: "/usr/bin/unfaird daemon"},
			{PID: 100, Comm: "kwin_wayland"},
			{PID: 101, Comm: "Xwayland"},
			{PID: 200, Comm: "ananicy-cpp"},
			{PID: 300, Comm: "osu!"},
		},
		gamemode: map[int]procfs.GamemodeDetection{},
	}

	rep := Run(context.Background(), Options{
		Version:       "0.1.0",
		ConfigPath:    cfgPath,
		ProcRoot:      procRoot,
		SysRoot:       sysRoot,
		OSReleasePath: osRel,
		SelfPID:       99999,
		Proc:          fp,
		DiscoverTopology: func() (*topology.Topology, error) {
			return &topology.Topology{
				DetectionMethod: "intel_pmu",
				Hybrid:          true,
				All:             []int{0, 1, 2, 3, 4, 5},
				PCoresPhys:      []int{0, 2},
				ECores:          []int{4, 5},
			}, nil
		},
		ProbeDaemon: func(context.Context, string) (dispatcher.DaemonStatus, error) {
			return dispatcher.DaemonStatus{
				Paused:               false,
				PowerProfile:         "performance",
				PowerProfilesEnabled: true,
			}, nil
		},
		QueryPowerProfile: func() string { return "performance" },
	})

	if rep.Summary.Overall != StatusOK || rep.Summary.Warn != 0 || rep.Summary.Fail != 0 {
		t.Fatalf("expected all-OK report, got summary=%+v checks=%+v", rep.Summary, rep.Checks)
	}
	if c := findCheck(t, rep, "sched_ext"); !strings.Contains(c.Summary, "lavd") {
		t.Fatalf("unexpected sched_ext summary: %+v", c)
	}
	if c := findCheck(t, rep, "capabilities"); c.Status != StatusOK {
		t.Fatalf("unexpected capabilities check: %+v", c)
	}
	if c := findCheck(t, rep, "ananicy"); c.Status != StatusOK {
		t.Fatalf("unexpected ananicy check: %+v", c)
	}
}

func TestDoctor_DetectsConflictsWarningsAndFailures(t *testing.T) {
	root := t.TempDir()
	procRoot := filepath.Join(root, "proc")
	sysRoot := filepath.Join(root, "sys")
	cfgDir := filepath.Join(root, "etc", "unfaird")
	ananicyDir := filepath.Join(root, "etc", "ananicy.d")
	unitPath := filepath.Join(root, "unfaird.service")
	sockPath := filepath.Join(root, "control.sock")

	// RT throttle disabled (-1) -> warn.
	writeFile(t, filepath.Join(procRoot, "sys", "kernel", "osrelease"), "6.12.0\n")
	writeFile(t, filepath.Join(procRoot, "sys", "kernel", "sched_rt_runtime_us"), "-1\n")
	writeFile(t, filepath.Join(procRoot, "sys", "kernel", "sched_rt_period_us"), "1000000\n")

	// Bad systemd unit with forbidden PrivateUsers=yes -> fail when daemon not running.
	writeFile(t, unitPath, `[Service]
PrivateUsers=yes
AmbientCapabilities=CAP_SYS_NICE CAP_SYS_RESOURCE CAP_NET_ADMIN CAP_SYS_PTRACE CAP_DAC_READ_SEARCH
`)

	cfgPath := filepath.Join(cfgDir, "config.hjson")
	writeFile(t, cfgPath, fmt.Sprintf(`{
		socket_path: %q
		enabled_profiles: ["osu"]
		ananicy: { enabled: true, rules_dir: %q }
	}`, sockPath, ananicyDir))
	writeFile(t, filepath.Join(cfgDir, "profiles", "defaults", "osu.hjson"), `{
		name: "osu"
		match: { comm_regex: "^osu!$" }
		general: { scheduler: "OTHER", nice: -10, affinity: "all" }
	}`)

	// Empty ananicy dir (missing 99-unfaird-*.rules) -> out-of-sync warn.
	if err := os.MkdirAll(ananicyDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Socket exists, probe returns EACCES -> permission denied warn.
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(sockPath, 0o660); err != nil {
		t.Fatal(err)
	}

	fp := &fakeProc{
		procs: []config.ProcessIdentity{
			{PID: 200, Comm: "ananicy-cpp"},
			{PID: 250, Comm: "gamemoded"},
			{PID: 300, Comm: "osu!"},
		},
		gamemode: map[int]procfs.GamemodeDetection{
			300: {Detected: true, Source: "maps: libgamemodeauto.so.0"},
		},
	}

	rep := Run(context.Background(), Options{
		Version:       "0.1.0",
		ConfigPath:    cfgPath,
		ProcRoot:      procRoot,
		SysRoot:       sysRoot,
		UnitPaths:     []string{unitPath},
		SelfPID:       99999,
		Proc:          fp,
		DiscoverTopology: func() (*topology.Topology, error) {
			return &topology.Topology{
				DetectionMethod: "smp",
				All:             []int{0, 1, 2, 3},
				PCoresPhys:      []int{0, 1, 2, 3},
			}, nil
		},
		ProbeDaemon: func(context.Context, string) (dispatcher.DaemonStatus, error) {
			return dispatcher.DaemonStatus{}, syscall.EACCES
		},
		QueryPowerProfile: func() string { return "unknown" },
	})

	if rep.Summary.Overall != StatusFail {
		t.Fatalf("expected Overall=fail, got %+v", rep.Summary)
	}
	if c := findCheck(t, rep, "kernel"); c.Status != StatusWarn {
		t.Fatalf("kernel check = %+v, want warn", c)
	}
	if c := findCheck(t, rep, "capabilities"); c.Status != StatusFail || !strings.Contains(c.Detail, "PrivateUsers") {
		t.Fatalf("capabilities check = %+v, want fail mentioning PrivateUsers", c)
	}
	if c := findCheck(t, rep, "daemon_ipc"); c.Status != StatusWarn || !strings.Contains(c.Hint, "usermod") {
		t.Fatalf("daemon_ipc check = %+v, want warn with usermod hint", c)
	}
	if c := findCheck(t, rep, "ananicy"); c.Status != StatusWarn || !strings.Contains(c.Summary, "out of sync") {
		t.Fatalf("ananicy check = %+v, want warn out of sync", c)
	}
	if c := findCheck(t, rep, "gamemoded"); c.Status != StatusWarn || !strings.Contains(c.Detail, "libgamemodeauto.so.0") {
		t.Fatalf("gamemoded check = %+v, want warn mentioning libgamemodeauto.so.0", c)
	}
	if c := findCheck(t, rep, "power_profiles"); c.Status != StatusWarn {
		t.Fatalf("power_profiles check = %+v, want warn", c)
	}
}
