package doctor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/totallynotzahar/unfairD/internal/ananicy"
	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
	"github.com/totallynotzahar/unfairD/internal/ipc"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/sensors"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

// Severity classifies the outcome of a single diagnostic check.
type Severity string

const (
	StatusOK   Severity = "ok"
	StatusInfo Severity = "info"
	StatusWarn Severity = "warn"
	StatusFail Severity = "fail"
)

// Linux capability bit numbers (<linux/capability.h>) required by the unfaird daemon.
const (
	capDacReadSearch = 2
	capNetAdmin      = 12
	capSysPtrace     = 19
	capSysNice       = 23
	capSysResource   = 24
)

type capSpec struct {
	name string
	bit  uint
}

var requiredCaps = []capSpec{
	{name: "CAP_SYS_NICE", bit: capSysNice},
	{name: "CAP_SYS_RESOURCE", bit: capSysResource},
	{name: "CAP_NET_ADMIN", bit: capNetAdmin},
	{name: "CAP_SYS_PTRACE", bit: capSysPtrace},
	{name: "CAP_DAC_READ_SEARCH", bit: capDacReadSearch},
}

// Check represents one structured read-only diagnostic check.
type Check struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Status  Severity `json:"status"`
	Summary string   `json:"summary"`
	Detail  string   `json:"detail,omitempty"`
	Hint    string   `json:"hint,omitempty"`
}

// Summary aggregates check counts and the worst severity across a Report.
type Summary struct {
	OK      int      `json:"ok"`
	Info    int      `json:"info"`
	Warn    int      `json:"warn"`
	Fail    int      `json:"fail"`
	Overall Severity `json:"overall"`
}

// Report is the complete output of `unfaird doctor`.
type Report struct {
	Version     string    `json:"version"`
	GeneratedAt time.Time `json:"generated_at"`
	ConfigPath  string    `json:"config_path"`
	SocketPath  string    `json:"socket_path"`
	Checks      []Check   `json:"checks"`
	Summary     Summary   `json:"summary"`
}

// Options configures read-only system probes for Run. Unset fields default to standard Linux paths.
type Options struct {
	Version           string
	ConfigPath        string
	SocketPath        string
	ProcRoot          string
	SysRoot           string
	OSReleasePath     string
	UnitPaths         []string
	SelfPID           int
	Proc              procfs.Reader
	DiscoverTopology  func() (*topology.Topology, error)
	ProbeDaemon       func(ctx context.Context, socketPath string) (dispatcher.DaemonStatus, error)
	QueryPowerProfile func() string
}

// Run executes all read-only environment diagnostics and returns a structured Report.
func Run(ctx context.Context, opts Options) Report {
	if opts.ProcRoot == "" {
		opts.ProcRoot = "/proc"
	}
	if opts.SysRoot == "" {
		opts.SysRoot = "/sys"
	}
	if opts.OSReleasePath == "" {
		opts.OSReleasePath = "/etc/os-release"
	}
	if len(opts.UnitPaths) == 0 {
		opts.UnitPaths = []string{
			"/etc/systemd/system/unfaird.service",
			"/usr/lib/systemd/system/unfaird.service",
			"/lib/systemd/system/unfaird.service",
		}
	}
	if opts.SelfPID <= 0 {
		opts.SelfPID = os.Getpid()
	}
	if opts.Proc == nil {
		if opts.ProcRoot == "/proc" {
			opts.Proc = procfs.NewLinuxReader()
		} else {
			opts.Proc = procfs.NewLinuxReaderAt(opts.ProcRoot)
		}
	}
	if opts.DiscoverTopology == nil {
		opts.DiscoverTopology = topology.Discover
	}
	if opts.ProbeDaemon == nil {
		opts.ProbeDaemon = func(c context.Context, sock string) (dispatcher.DaemonStatus, error) {
			return ipc.NewClient(sock).Status(c)
		}
	}
	if opts.QueryPowerProfile == nil {
		opts.QueryPowerProfile = func() string {
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			ps := sensors.NewDBusPowerSensor(quiet)
			prof := ps.CurrentProfile()
			_ = ps.Close()
			return prof
		}
	}

	var cfg *config.GlobalConfig
	var cfgErr error
	if strings.TrimSpace(opts.ConfigPath) != "" {
		cfg, cfgErr = config.Load(opts.ConfigPath)
	}

	socketPath := strings.TrimSpace(opts.SocketPath)
	if socketPath == "" && cfg != nil && strings.TrimSpace(cfg.SocketPath) != "" {
		socketPath = cfg.SocketPath
	}
	if socketPath == "" {
		socketPath = config.DefaultSocketPath
	}

	procs, procErr := opts.Proc.ListProcesses()

	report := Report{
		Version:     opts.Version,
		GeneratedAt: time.Now().UTC(),
		ConfigPath:  opts.ConfigPath,
		SocketPath:  socketPath,
		Checks:      make([]Check, 0, 10),
	}

	report.Checks = append(report.Checks, checkKernel(opts.ProcRoot, opts.OSReleasePath))
	report.Checks = append(report.Checks, checkSchedExt(opts.SysRoot))
	report.Checks = append(report.Checks, checkTopology(opts.DiscoverTopology))
	report.Checks = append(report.Checks, checkConfig(opts.ConfigPath, cfg, cfgErr))

	daemonCheck, liveStatus, daemonConnected := checkDaemonIPC(ctx, socketPath, opts.ProbeDaemon)
	report.Checks = append(report.Checks, daemonCheck)

	report.Checks = append(report.Checks, checkCapabilities(opts.ProcRoot, opts.UnitPaths, procs, opts.SelfPID))
	report.Checks = append(report.Checks, checkPowerProfiles(cfg, liveStatus, daemonConnected, opts.QueryPowerProfile))
	report.Checks = append(report.Checks, checkCompositor(procs, procErr))
	report.Checks = append(report.Checks, checkAnanicy(cfg, procs))
	report.Checks = append(report.Checks, checkGamemode(cfg, opts.Proc, procs, opts.SelfPID))

	report.Summary = summarizeChecks(report.Checks)
	return report
}

func checkKernel(procRoot, osReleasePath string) Check {
	release := readTrimmed(filepath.Join(procRoot, "sys", "kernel", "osrelease"))
	if release == "" {
		release = "unknown"
	}
	distro := parseOSReleasePrettyName(osReleasePath)
	rtRuntime := readTrimmed(filepath.Join(procRoot, "sys", "kernel", "sched_rt_runtime_us"))
	rtPeriod := readTrimmed(filepath.Join(procRoot, "sys", "kernel", "sched_rt_period_us"))

	summary := release
	if distro != "" {
		summary += " (" + distro + ")"
	}
	if rtRuntime != "" && rtPeriod != "" {
		summary += fmt.Sprintf(" · RT throttle %s/%s us", rtRuntime, rtPeriod)
	}

	if rtRuntime == "-1" {
		return Check{
			ID:      "kernel",
			Name:    "Kernel & RT Throttle",
			Status:  StatusWarn,
			Summary: summary,
			Detail:  "kernel.sched_rt_runtime_us is -1 (kernel RT bandwidth throttling disabled)",
			Hint:    "Consider keeping default kernel.sched_rt_runtime_us=950000 as a kernel runaway-RT safety net.",
		}
	}
	return Check{
		ID:      "kernel",
		Name:    "Kernel & RT Throttle",
		Status:  StatusOK,
		Summary: summary,
	}
}

func checkSchedExt(sysRoot string) Check {
	statePath := filepath.Join(sysRoot, "kernel", "sched_ext", "state")
	state := readTrimmed(statePath)
	if state == "" {
		return Check{
			ID:      "sched_ext",
			Name:    "Kernel Scheduler (scx)",
			Status:  StatusInfo,
			Summary: "sched_ext not exposed (using kernel EEVDF/CFS)",
		}
	}
	if state == "enabled" {
		ops := readTrimmed(filepath.Join(sysRoot, "kernel", "sched_ext", "root", "ops"))
		if ops == "" {
			ops = "unknown"
		}
		return Check{
			ID:      "sched_ext",
			Name:    "Kernel Scheduler (scx)",
			Status:  StatusOK,
			Summary: fmt.Sprintf("sched_ext active (%s)", ops),
		}
	}
	return Check{
		ID:      "sched_ext",
		Name:    "Kernel Scheduler (scx)",
		Status:  StatusInfo,
		Summary: fmt.Sprintf("sched_ext available (%s; using kernel EEVDF/CFS)", state),
	}
}

func checkTopology(discover func() (*topology.Topology, error)) Check {
	topo, err := discover()
	if err != nil {
		return Check{
			ID:      "topology",
			Name:    "CPU Topology",
			Status:  StatusFail,
			Summary: fmt.Sprintf("topology discovery failed: %v", err),
		}
	}
	kind := "SMP"
	if topo.Hybrid {
		kind = "Hybrid P/E"
	}
	summary := fmt.Sprintf("%s (%s) · all=%s · p_cores_phys=%s",
		kind,
		topo.DetectionMethod,
		topology.FormatCPUList(topo.All),
		topology.FormatCPUList(topo.PCoresPhys),
	)
	if len(topo.ECores) > 0 {
		summary += " · e_cores=" + topology.FormatCPUList(topo.ECores)
	}
	return Check{
		ID:      "topology",
		Name:    "CPU Topology",
		Status:  StatusOK,
		Summary: summary,
	}
}

func checkConfig(path string, cfg *config.GlobalConfig, err error) Check {
	if strings.TrimSpace(path) == "" {
		return Check{
			ID:      "config",
			Name:    "Configuration",
			Status:  StatusFail,
			Summary: "no configuration path provided",
		}
	}
	if err != nil {
		return Check{
			ID:      "config",
			Name:    "Configuration",
			Status:  StatusFail,
			Summary: fmt.Sprintf("failed to load %s: %v", path, err),
			Hint:    "Verify config path with --config or install default configs into /etc/unfaird/.",
		}
	}

	summary := fmt.Sprintf("%s (%d/%d profiles enabled · rt_time_limit=%s · comp max=%d)",
		cfg.ConfigPath,
		len(cfg.Profiles),
		len(cfg.AvailableProfiles),
		cfg.RTTimeLimit.String(),
		cfg.Compositor.MaxPriority,
	)
	if len(cfg.Warnings) > 0 {
		lines := make([]string, 0, len(cfg.Warnings))
		for _, w := range cfg.Warnings {
			lines = append(lines, w.String())
		}
		return Check{
			ID:      "config",
			Name:    "Configuration",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("%s · %d warning(s)", summary, len(cfg.Warnings)),
			Detail:  strings.Join(lines, "; "),
			Hint:    "Inspect warnings with `unfaird profile show <name>` or `unfaird dry-run`.",
		}
	}
	return Check{
		ID:      "config",
		Name:    "Configuration",
		Status:  StatusOK,
		Summary: summary,
	}
}

func checkDaemonIPC(
	ctx context.Context,
	socketPath string,
	probe func(ctx context.Context, socketPath string) (dispatcher.DaemonStatus, error),
) (Check, dispatcher.DaemonStatus, bool) {
	fi, err := os.Lstat(socketPath)
	if err != nil {
		if os.IsNotExist(err) {
			return Check{
				ID:      "daemon_ipc",
				Name:    "Daemon & Control Socket",
				Status:  StatusWarn,
				Summary: fmt.Sprintf("socket not found (%s) — daemon not running", socketPath),
				Hint:    "Start the service with `sudo systemctl enable --now unfaird`.",
			}, dispatcher.DaemonStatus{}, false
		}
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) {
			return Check{
				ID:      "daemon_ipc",
				Name:    "Daemon & Control Socket",
				Status:  StatusWarn,
				Summary: fmt.Sprintf("cannot access %s (%v)", socketPath, err),
				Hint:    "Add your user to the `unfaird` group: `sudo usermod -aG unfaird $USER` and re-login.",
			}, dispatcher.DaemonStatus{}, false
		}
		return Check{
			ID:      "daemon_ipc",
			Name:    "Daemon & Control Socket",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("stat %s failed: %v", socketPath, err),
		}, dispatcher.DaemonStatus{}, false
	}

	if fi.Mode()&os.ModeSocket == 0 {
		return Check{
			ID:      "daemon_ipc",
			Name:    "Daemon & Control Socket",
			Status:  StatusFail,
			Summary: fmt.Sprintf("%s exists but is not a Unix socket", socketPath),
		}, dispatcher.DaemonStatus{}, false
	}

	perm := fi.Mode().Perm()
	ownerInfo := formatSocketOwner(fi)

	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	st, err := probe(probeCtx, socketPath)
	if err != nil {
		if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			return Check{
				ID:      "daemon_ipc",
				Name:    "Daemon & Control Socket",
				Status:  StatusWarn,
				Summary: fmt.Sprintf("socket %s (%04o %s) — permission denied", socketPath, perm, ownerInfo),
				Hint:    "Add your user to the `unfaird` group: `sudo usermod -aG unfaird $USER` and re-login.",
			}, dispatcher.DaemonStatus{}, false
		}
		return Check{
			ID:      "daemon_ipc",
			Name:    "Daemon & Control Socket",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("socket %s (%04o %s) unreachable: %v", socketPath, perm, ownerInfo, err),
			Hint:    "Check service state with `systemctl status unfaird` (socket may be stale).",
		}, dispatcher.DaemonStatus{}, false
	}

	stateStr := "ACTIVE"
	if st.Paused {
		stateStr = "PAUSED"
	}
	summary := fmt.Sprintf("%s · %s (%04o %s) · managed=%d · power=%s",
		stateStr, socketPath, perm, ownerInfo, len(st.Managed), st.PowerProfile)

	if perm&0o002 != 0 {
		return Check{
			ID:      "daemon_ipc",
			Name:    "Daemon & Control Socket",
			Status:  StatusWarn,
			Summary: summary,
			Detail:  fmt.Sprintf("control socket is world-writable (%04o); expected 0660", perm),
			Hint:    "Restart unfaird to reset socket permissions to 0660.",
		}, st, true
	}

	return Check{
		ID:      "daemon_ipc",
		Name:    "Daemon & Control Socket",
		Status:  StatusOK,
		Summary: summary,
	}, st, true
}

func checkCapabilities(procRoot string, unitPaths []string, procs []config.ProcessIdentity, selfPID int) Check {
	// 1. Prefer inspecting the live running unfaird daemon process's CapEff in /proc/<pid>/status.
	if daemonPID := findRunningDaemonPID(procs, selfPID); daemonPID > 0 {
		capEff, err := readCapEff(filepath.Join(procRoot, strconv.Itoa(daemonPID), "status"))
		if err == nil {
			missing := missingCaps(capEff)
			if len(missing) == 0 {
				names := make([]string, len(requiredCaps))
				for i, c := range requiredCaps {
					names[i] = c.name
				}
				return Check{
					ID:      "capabilities",
					Name:    "Capabilities & Sandbox",
					Status:  StatusOK,
					Summary: fmt.Sprintf("running daemon PID %d has all %d required capabilities", daemonPID, len(requiredCaps)),
					Detail:  strings.Join(names, ", "),
				}
			}
			return Check{
				ID:      "capabilities",
				Name:    "Capabilities & Sandbox",
				Status:  StatusFail,
				Summary: fmt.Sprintf("running daemon PID %d missing capabilities: %s", daemonPID, strings.Join(missing, ", ")),
				Hint:    fmt.Sprintf("Ensure AmbientCapabilities and CapabilityBoundingSet in unfaird.service include all %d required capabilities.", len(requiredCaps)),
			}
		}
	}

	// 2. Daemon not running (or status unreadable): inspect installed systemd unit file if present.
	for _, path := range unitPaths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		text := string(raw)
		var issues []string
		for _, capItem := range requiredCaps {
			if !strings.Contains(text, capItem.name) {
				issues = append(issues, "missing "+capItem.name)
			}
		}
		if hasSystemdDirectiveTrue(text, "PrivateUsers") {
			issues = append(issues, "forbidden PrivateUsers=yes (breaks Netlink CN_IDX_PROC)")
		}
		if hasSystemdDirectiveTrue(text, "PrivateNetwork") {
			issues = append(issues, "forbidden PrivateNetwork=yes (breaks Netlink CN_IDX_PROC)")
		}
		if len(issues) > 0 {
			return Check{
				ID:      "capabilities",
				Name:    "Capabilities & Sandbox",
				Status:  StatusFail,
				Summary: fmt.Sprintf("systemd unit %s has invalid directives", path),
				Detail:  strings.Join(issues, "; "),
				Hint:    "Reinstall the upstream packaging/systemd/unfaird.service unit.",
			}
		}
		return Check{
			ID:      "capabilities",
			Name:    "Capabilities & Sandbox",
			Status:  StatusInfo,
			Summary: fmt.Sprintf("daemon not running; unit %s declares all %d required capabilities", path, len(requiredCaps)),
		}
	}

	return Check{
		ID:      "capabilities",
		Name:    "Capabilities & Sandbox",
		Status:  StatusInfo,
		Summary: "daemon not running and systemd unit not found in standard paths",
		Hint:    "Install via `make arch-install` or `./install.sh` to provision User=unfaird and required capabilities.",
	}
}

func checkPowerProfiles(
	cfg *config.GlobalConfig,
	liveStatus dispatcher.DaemonStatus,
	daemonConnected bool,
	queryPower func() string,
) Check {
	if cfg != nil && !cfg.Sensors.PowerProfiles.IsEnabled() {
		return Check{
			ID:      "power_profiles",
			Name:    "Power Profiles (D-Bus)",
			Status:  StatusInfo,
			Summary: "disabled in config (sensors.power_profiles.enabled: false); locked to general policies",
		}
	}

	prof := ""
	if daemonConnected && liveStatus.PowerProfilesEnabled {
		prof = liveStatus.PowerProfile
	}
	if prof == "" || prof == sensors.PowerProfileUnknown {
		prof = queryPower()
	}

	switch strings.ToLower(strings.TrimSpace(prof)) {
	case "performance", "balanced", "power-saver":
		return Check{
			ID:      "power_profiles",
			Name:    "Power Profiles (D-Bus)",
			Status:  StatusOK,
			Summary: fmt.Sprintf("active profile: %s (power-profiles-daemon reachable)", prof),
		}
	default:
		return Check{
			ID:      "power_profiles",
			Name:    "Power Profiles (D-Bus)",
			Status:  StatusWarn,
			Summary: "power-profiles-daemon unavailable over system D-Bus (profiles fall back to general)",
			Hint:    "Enable power-profiles-daemon, or set `sensors.power_profiles.enabled: false` on desktops.",
		}
	}
}

func checkCompositor(procs []config.ProcessIdentity, procErr error) Check {
	if procErr != nil {
		return Check{
			ID:      "compositor",
			Name:    "Graphical Compositor",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("could not scan /proc: %v", procErr),
		}
	}
	stack := compositor.DetectStack(procs)
	if stack.Kind == compositor.StackNone {
		return Check{
			ID:      "compositor",
			Name:    "Graphical Compositor",
			Status:  StatusInfo,
			Summary: "none detected (headless or TTY session)",
		}
	}
	names := make([]string, 0, len(stack.Processes))
	for _, dp := range stack.Processes {
		names = append(names, fmt.Sprintf("%s (PID %d)", dp.Role, dp.PID))
	}
	return Check{
		ID:      "compositor",
		Name:    "Graphical Compositor",
		Status:  StatusOK,
		Summary: fmt.Sprintf("%s (%s)", stack.Kind, strings.Join(names, ", ")),
	}
}

func checkAnanicy(cfg *config.GlobalConfig, procs []config.ProcessIdentity) Check {
	running := false
	for _, p := range procs {
		if p.Comm == "ananicy-cpp" {
			running = true
			break
		}
	}

	rulesDir := config.DefaultAnanicyRulesDir
	if cfg != nil && strings.TrimSpace(cfg.Ananicy.RulesDir) != "" {
		rulesDir = cfg.Ananicy.RulesDir
	}
	dirExists := false
	if fi, err := os.Stat(rulesDir); err == nil && fi.IsDir() {
		dirExists = true
	}

	if !running && !dirExists {
		return Check{
			ID:      "ananicy",
			Name:    "ananicy-cpp Coexistence",
			Status:  StatusOK,
			Summary: "ananicy-cpp not detected (no conflict)",
		}
	}

	if cfg == nil {
		return Check{
			ID:      "ananicy",
			Name:    "ananicy-cpp Coexistence",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("ananicy rules dir %s present (config unavailable to check sync)", rulesDir),
		}
	}

	if !cfg.Ananicy.IsEnabled() {
		if running {
			return Check{
				ID:      "ananicy",
				Name:    "ananicy-cpp Coexistence",
				Status:  StatusWarn,
				Summary: "ananicy-cpp is running while ananicy.enabled is false",
				Hint:    "Enable `ananicy.enabled: true` and run `sudo unfaird ananicy sync` so ananicy-cpp does not overwrite unfairD priorities.",
			}
		}
		return Check{
			ID:      "ananicy",
			Name:    "ananicy-cpp Coexistence",
			Status:  StatusInfo,
			Summary: "ananicy.enabled is false and ananicy-cpp is not running",
		}
	}

	res, err := ananicy.Sync(cfg, ananicy.SyncOptions{
		RulesDir:      rulesDir,
		DryRun:        true,
		QuietIfAbsent: true,
		NoReload:      true,
	})
	if err != nil {
		return Check{
			ID:      "ananicy",
			Name:    "ananicy-cpp Coexistence",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("unable to inspect %s: %v", rulesDir, err),
		}
	}
	if res.DirAbsent {
		if running {
			return Check{
				ID:      "ananicy",
				Name:    "ananicy-cpp Coexistence",
				Status:  StatusWarn,
				Summary: fmt.Sprintf("ananicy-cpp is running but %s does not exist", rulesDir),
				Hint:    "Check `ananicy.rules_dir` in config.hjson.",
			}
		}
		return Check{
			ID:      "ananicy",
			Name:    "ananicy-cpp Coexistence",
			Status:  StatusOK,
			Summary: "ananicy-cpp not installed",
		}
	}

	if res.Changed() {
		var parts []string
		if len(res.Created) > 0 {
			parts = append(parts, fmt.Sprintf("missing=%d", len(res.Created)))
		}
		if len(res.Updated) > 0 {
			parts = append(parts, fmt.Sprintf("outdated=%d", len(res.Updated)))
		}
		if len(res.Removed) > 0 {
			parts = append(parts, fmt.Sprintf("stale=%d", len(res.Removed)))
		}
		state := "installed"
		if running {
			state = "running"
		}
		return Check{
			ID:      "ananicy",
			Name:    "ananicy-cpp Coexistence",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("ananicy-cpp %s; %s overrides out of sync (%s)", state, rulesDir, strings.Join(parts, ", ")),
			Hint:    "Run `sudo unfaird ananicy sync` (or restart unfaird.service) to synchronize 99-unfaird-*.rules.",
		}
	}

	state := "rules dir present"
	if running {
		state = "running"
	}
	return Check{
		ID:      "ananicy",
		Name:    "ananicy-cpp Coexistence",
		Status:  StatusOK,
		Summary: fmt.Sprintf("ananicy-cpp %s; %d managed override file(s) in sync", state, len(res.Unchanged)),
	}
}

func checkGamemode(cfg *config.GlobalConfig, proc procfs.Reader, procs []config.ProcessIdentity, selfPID int) Check {
	gamemodedRunning := false
	for _, p := range procs {
		if p.Comm == "gamemoded" {
			gamemodedRunning = true
			break
		}
	}

	var wrapped []string
	if cfg != nil {
		if det, ok := proc.(procfs.GamemodeDetector); ok {
			for _, p := range procs {
				prof := cfg.MatchProcessWithSelfPID(p, selfPID)
				if prof == nil {
					continue
				}
				res, err := det.DetectGamemode(p.PID)
				if err == nil && res.Detected {
					wrapped = append(wrapped, fmt.Sprintf("PID %d (%s, profile=%s, %s)", p.PID, p.Comm, prof.Name, res.Source))
				}
			}
		}
	}

	if len(wrapped) > 0 {
		slices.Sort(wrapped)
		return Check{
			ID:      "gamemoded",
			Name:    "gamemoded / gamemoderun",
			Status:  StatusWarn,
			Summary: fmt.Sprintf("libgamemodeauto.so detected on %d managed process(es)", len(wrapped)),
			Detail:  strings.Join(wrapped, "; "),
			Hint:    "Remove `gamemoderun` from launch options; gamemoded pins P-cores w/ HT and conflicts with unfairD affinity and revert.",
		}
	}
	if gamemodedRunning {
		return Check{
			ID:      "gamemoded",
			Name:    "gamemoded / gamemoderun",
			Status:  StatusInfo,
			Summary: "gamemoded is running; no managed processes currently wrapped with libgamemodeauto.so",
			Hint:    "Do not wrap unfairD-managed games with `gamemoderun`.",
		}
	}
	return Check{
		ID:      "gamemoded",
		Name:    "gamemoded / gamemoderun",
		Status:  StatusOK,
		Summary: "no gamemoded or gamemoderun conflict detected",
	}
}

func summarizeChecks(checks []Check) Summary {
	s := Summary{Overall: StatusOK}
	for _, c := range checks {
		switch c.Status {
		case StatusOK:
			s.OK++
		case StatusInfo:
			s.Info++
		case StatusWarn:
			s.Warn++
			if s.Overall != StatusFail {
				s.Overall = StatusWarn
			}
		case StatusFail:
			s.Fail++
			s.Overall = StatusFail
		}
	}
	return s
}

func findRunningDaemonPID(procs []config.ProcessIdentity, selfPID int) int {
	fallback := 0
	for _, p := range procs {
		if p.PID <= 0 || p.PID == selfPID || p.Comm != "unfaird" {
			continue
		}
		if strings.Contains(p.Cmdline, "daemon") {
			return p.PID
		}
		if fallback == 0 {
			fallback = p.PID
		}
	}
	return fallback
}

func readCapEff(statusPath string) (uint64, error) {
	f, err := os.Open(statusPath)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "CapEff:") {
			hexStr := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
			return strconv.ParseUint(hexStr, 16, 64)
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("CapEff not found in %s", statusPath)
}

func missingCaps(capEff uint64) []string {
	var missing []string
	for _, c := range requiredCaps {
		if capEff&(uint64(1)<<c.bit) == 0 {
			missing = append(missing, c.name)
		}
	}
	return missing
}

func hasSystemdDirectiveTrue(unitText, key string) bool {
	sc := bufio.NewScanner(strings.NewReader(unitText))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.TrimSpace(k) == key {
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "yes", "true", "1", "on":
				return true
			}
		}
	}
	return false
}

func formatSocketOwner(fi os.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	uidStr := strconv.FormatUint(uint64(st.Uid), 10)
	gidStr := strconv.FormatUint(uint64(st.Gid), 10)
	uName := uidStr
	if u, err := user.LookupId(uidStr); err == nil && u.Username != "" {
		uName = u.Username
	}
	gName := gidStr
	if g, err := user.LookupGroupId(gidStr); err == nil && g.Name != "" {
		gName = g.Name
	}
	return uName + ":" + gName
}

func readTrimmed(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func parseOSReleasePrettyName(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "PRETTY_NAME=") {
			val := strings.TrimPrefix(line, "PRETTY_NAME=")
			return strings.Trim(val, `"'`)
		}
	}
	return ""
}
