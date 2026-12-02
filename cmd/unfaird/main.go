package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/totallynotzahar/unfairD/internal/ananicy"
	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/ipc"
	"github.com/totallynotzahar/unfairD/internal/procfs"
	"github.com/totallynotzahar/unfairD/internal/sensors"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

const (
	version           = "0.1.0"
	defaultConfigPath = "/etc/unfaird/config.hjson"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "version", "--version", "-v":
		fmt.Printf("unfaird %s\n", version)
		return
	case "help", "--help", "-h":
		printUsage()
		return
	case "topology":
		err = runTopology(args)
	case "dry-run":
		err = runDryRun(args)
	case "profile":
		err = runProfile(args)
	case "ananicy":
		err = runAnanicy(args)
	case "daemon":
		err = runDaemon(args)
	case "status":
		err = runStatus(args)
	case "inspect":
		err = runInspect(args)
	case "reload":
		err = runReload(args)
	case "override":
		err = runOverride(args)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", cmd)
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "Usage: unfaird <command> [flags]")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Standalone commands (no daemon required):")
	fmt.Fprintln(os.Stderr, "  topology   Inspect sysfs CPU topology and semantic core roles")
	fmt.Fprintln(os.Stderr, "  dry-run    Evaluate config against live /proc without modifying any process")
	fmt.Fprintln(os.Stderr, "  profile    Inspect merged profiles and defaults/user sources (list | show <name>)")
	fmt.Fprintln(os.Stderr, "  ananicy    Manage automatic ananicy-cpp overrides (preview | sync | clean)")
	fmt.Fprintln(os.Stderr, "  version    Print unfaird version")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Daemon & IPC control commands:")
	fmt.Fprintln(os.Stderr, "  daemon     Run the adaptive CPU scheduler daemon")
	fmt.Fprintln(os.Stderr, "  status     Query live daemon status over Unix socket")
	fmt.Fprintln(os.Stderr, "  inspect    Inspect how the daemon classifies and schedules a PID")
	fmt.Fprintln(os.Stderr, "  reload     Reload HJSON configuration live")
	fmt.Fprintln(os.Stderr, "  override   Apply or clear a manual policy override for a profile or PID")
}

// --- Standalone Commands ---

func runTopology(args []string) error {
	fs := flag.NewFlagSet("topology", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output topology as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	topo, err := topology.Discover()
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(topo)
	}

	fmt.Printf("Detection method : %s\n", topo.DetectionMethod)
	fmt.Printf("Hybrid CPU       : %v\n", topo.Hybrid)
	fmt.Printf("all              : %s (%d CPUs)\n", topology.FormatCPUList(topo.All), len(topo.All))
	fmt.Printf("p_cores_all      : %s (%d CPUs)\n", topology.FormatCPUList(topo.PCoresAll), len(topo.PCoresAll))
	fmt.Printf("p_cores_phys     : %s (%d CPUs)\n", topology.FormatCPUList(topo.PCoresPhys), len(topo.PCoresPhys))
	if len(topo.ECores) > 0 {
		fmt.Printf("e_cores          : %s (%d CPUs)\n", topology.FormatCPUList(topo.ECores), len(topo.ECores))
	} else {
		fmt.Printf("e_cores          : none (falls back to all)\n")
	}
	for i, dom := range topo.L3Domains {
		fmt.Printf("l3_domain[%d]     : %s\n", i, topology.FormatCPUList(dom))
	}
	return nil
}

func runDryRun(args []string) error {
	fs := flag.NewFlagSet("dry-run", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config.hjson")
	powerProf := fs.String("power-profile", "", "override power profile (auto-detected via D-Bus if omitted)")
	asJSON := fs.Bool("json", false, "output dry-run report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	activePower := strings.TrimSpace(*powerProf)
	if activePower == "" {
		if cfg.Sensors.PowerProfiles.IsEnabled() {
			quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
			activePower = sensors.NewDBusPowerSensor(quiet).CurrentProfile()
		} else {
			activePower = "disabled"
		}
	}

	report, err := dispatcher.DryRun(cfg, procfs.NewLinuxReader(), activePower, os.Getpid())
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(report)
	}

	fmt.Printf("Config           : %s (%d profiles active)\n", cfg.ConfigPath, len(cfg.Profiles))
	fmt.Printf("Power profile    : %s (sensor_enabled=%v)\n", report.PowerProfile, report.PowerProfilesEnabled)
	fmt.Printf("Compositor stack : %s\n", report.CompositorStack)
	fmt.Printf("Active tags      : %s\n", formatListOrNone(report.ActiveTags))
	fmt.Printf("Desired max RT   : %d\n", report.DesiredMaxRT)
	fmt.Printf("Matched procs    : %d\n", len(report.Entries))
	printWarnings(report.Warnings)

	for _, entry := range report.Entries {
		fmt.Printf("\n  PID %-6d %-16s profile=%-12s mode=%-7s -> %s (comp_boost=%v)\n",
			entry.PID,
			entry.Identity.Comm,
			entry.Contract.ProfileName,
			entry.Contract.WorkerMode,
			entry.Contract.Policy().String(),
			entry.Contract.CompositorBoost,
		)
		for _, step := range entry.Contract.Trace {
			if step.Reason != "" {
				fmt.Printf("      [%s] %s (%s)\n", step.Stage, step.Summary, step.Reason)
			} else {
				fmt.Printf("      [%s] %s\n", step.Stage, step.Summary)
			}
		}
	}
	return nil
}

func runAnanicy(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: unfaird ananicy <preview|sync|clean> [flags]")
	}
	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "preview":
		fs := flag.NewFlagSet("ananicy preview", flag.ContinueOnError)
		cfgPath := fs.String("config", defaultConfigPath, "path to config.hjson")
		asJSON := fs.Bool("json", false, "output planned files as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		planned := ananicy.Plan(cfg)
		if *asJSON {
			return printJSON(planned)
		}
		fmt.Printf("Ananicy sync enabled : %v\n", cfg.Ananicy.IsEnabled())
		fmt.Printf("Target rules dir     : %s\n", cfg.Ananicy.RulesDir)
		fmt.Printf("Planned override files: %d\n", len(planned))
		for _, rf := range planned {
			fmt.Printf("\n--- %s (%s) ---\n%s", rf.Filename, rf.SourceID, rf.Content)
		}
		return nil

	case "sync":
		fs := flag.NewFlagSet("ananicy sync", flag.ContinueOnError)
		cfgPath := fs.String("config", defaultConfigPath, "path to config.hjson")
		rulesDir := fs.String("rules-dir", "", "override ananicy rules directory (defaults to config ananicy.rules_dir)")
		dryRun := fs.Bool("dry-run", false, "preview changes without writing files")
		noReload := fs.Bool("no-reload", false, "do not invoke ananicy-cpp --reload")
		quietAbsent := fs.Bool("quiet-if-absent", false, "succeed silently if the ananicy rules directory does not exist")
		asJSON := fs.Bool("json", false, "output sync result as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		res, err := ananicy.Sync(cfg, ananicy.SyncOptions{
			RulesDir:      *rulesDir,
			DryRun:        *dryRun,
			NoReload:      *noReload,
			QuietIfAbsent: *quietAbsent,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		printAnanicySyncResult(res)
		return nil

	case "clean":
		fs := flag.NewFlagSet("ananicy clean", flag.ContinueOnError)
		cfgPath := fs.String("config", defaultConfigPath, "optional path to config.hjson (used for rules_dir if present)")
		rulesDir := fs.String("rules-dir", "", "override ananicy rules directory")
		dryRun := fs.Bool("dry-run", false, "preview removals without deleting files")
		noReload := fs.Bool("no-reload", false, "do not invoke ananicy-cpp --reload")
		quietAbsent := fs.Bool("quiet-if-absent", false, "succeed silently if the ananicy rules directory does not exist")
		asJSON := fs.Bool("json", false, "output clean result as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		targetDir := *rulesDir
		reloadBin := config.DefaultAnanicyBin
		if targetDir == "" {
			if cfg, err := config.Load(*cfgPath); err == nil {
				targetDir = cfg.Ananicy.RulesDir
				reloadBin = cfg.Ananicy.ReloadBin
			} else {
				targetDir = config.DefaultAnanicyRulesDir
			}
		}
		res, err := ananicy.Clean(targetDir, reloadBin, ananicy.SyncOptions{
			DryRun:        *dryRun,
			NoReload:      *noReload,
			QuietIfAbsent: *quietAbsent,
		})
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(res)
		}
		printAnanicySyncResult(res)
		return nil

	default:
		return fmt.Errorf("unknown ananicy subcommand %q (expected preview, sync, or clean)", sub)
	}
}

func printAnanicySyncResult(res ananicy.SyncResult) {
	if res.DirAbsent {
		fmt.Printf("ananicy rules dir %s not found; skipping.\n", res.RulesDir)
		return
	}
	mode := "Synced"
	if res.DryRun {
		mode = "Dry-run"
	}
	fmt.Printf("%s %s: created=%d updated=%d unchanged=%d removed=%d\n",
		mode, res.RulesDir, len(res.Created), len(res.Updated), len(res.Unchanged), len(res.Removed))
	if len(res.Created) > 0 {
		fmt.Printf("  created  : %s\n", strings.Join(res.Created, ", "))
	}
	if len(res.Updated) > 0 {
		fmt.Printf("  updated  : %s\n", strings.Join(res.Updated, ", "))
	}
	if len(res.Removed) > 0 {
		fmt.Printf("  removed  : %s\n", strings.Join(res.Removed, ", "))
	}
	if res.Reloaded {
		fmt.Printf("  reload   : ananicy-cpp reloaded\n")
	} else if res.ReloadSkipped != "" {
		fmt.Printf("  reload   : skipped (%s)\n", res.ReloadSkipped)
	}
}

// --- Daemon ---

type daemonIPCHandler struct {
	mu      sync.Mutex
	cfgPath string
	disp    *dispatcher.Dispatcher
	logger  *slog.Logger
}

func (h *daemonIPCHandler) Status(ctx context.Context) (dispatcher.DaemonStatus, error) {
	return h.disp.Status(ctx)
}

func (h *daemonIPCHandler) Inspect(ctx context.Context, pid int) (dispatcher.InspectResult, error) {
	return h.disp.Inspect(ctx, pid)
}

func (h *daemonIPCHandler) Reload(ctx context.Context, configPath string) (ipc.ReloadResult, error) {
	h.mu.Lock()
	path := h.cfgPath
	if strings.TrimSpace(configPath) != "" {
		path = configPath
	}
	h.mu.Unlock()

	newCfg, err := config.Load(path)
	if err != nil {
		return ipc.ReloadResult{}, err
	}
	if err := h.disp.Reload(ctx, newCfg); err != nil {
		return ipc.ReloadResult{}, err
	}

	h.mu.Lock()
	h.cfgPath = path
	h.mu.Unlock()

	h.logger.Info("daemon: configuration reloaded", "path", path, "profiles", len(newCfg.Profiles), "warnings", len(newCfg.Warnings))
	return ipc.ReloadResult{
		ConfigPath:     path,
		ProfilesLoaded: len(newCfg.Profiles),
		Warnings:       newCfg.Warnings,
	}, nil
}

func (h *daemonIPCHandler) Override(ctx context.Context, target string, pol *config.Policy, clear bool) (ipc.OverrideResult, error) {
	var applied *config.Policy
	if !clear {
		if pol == nil {
			return ipc.OverrideResult{}, errors.New("override requires policy or --clear")
		}
		cp := *pol
		applied = &cp
	}
	warns := h.disp.CheckManualOverrideWarnings(ctx, target, applied)
	for _, w := range warns {
		h.logger.Warn("manual override warning", "code", w.Code, "target", target, "message", w.Message)
	}
	if err := h.disp.SetManualOverride(ctx, target, applied); err != nil {
		return ipc.OverrideResult{}, err
	}
	return ipc.OverrideResult{
		Target:   target,
		Cleared:  clear,
		Policy:   applied,
		Warnings: warns,
	}, nil
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ContinueOnError)
	cfgPath := fs.String("config", defaultConfigPath, "path to config.hjson")
	socketOverride := fs.String("socket", "", "override Unix control socket path")
	logLevelOverride := fs.String("log-level", "", "override log level (debug, info, warn, error)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	socketPath := cfg.SocketPath
	if strings.TrimSpace(*socketOverride) != "" {
		socketPath = strings.TrimSpace(*socketOverride)
	}
	levelStr := cfg.LogLevel
	if strings.TrimSpace(*logLevelOverride) != "" {
		levelStr = strings.TrimSpace(*logLevelOverride)
	}

	logger := newLogger(levelStr)
	logger.Info("unfaird starting",
		"version", version,
		"config", cfg.ConfigPath,
		"profiles", len(cfg.Profiles),
		"socket", socketPath,
	)

	topo, err := topology.Discover()
	if err != nil {
		return fmt.Errorf("discover CPU topology: %w", err)
	}
	logger.Info("CPU topology discovered",
		"method", topo.DetectionMethod,
		"hybrid", topo.Hybrid,
		"all", topology.FormatCPUList(topo.All),
		"p_cores_phys", topology.FormatCPUList(topo.PCoresPhys),
		"e_cores", topology.FormatCPUList(topo.ECores),
	)

	proc := procfs.NewLinuxReader()
	enf := enforcer.New(proc, enforcer.NewLinuxSyscalls())
	enf.SetRTTimeLimitUS(cfg.RTTimeLimitUS())
	comp := compositor.NewManager(cfg.Compositor, proc, enf)
	netlinkSensor := sensors.NewNetlinkProcSensor()
	powerSensor := sensors.NewDBusPowerSensor(logger)

	disp, err := dispatcher.New(dispatcher.Options{
		Config:      cfg,
		Topology:    topo,
		Proc:        proc,
		Enforcer:    enf,
		Compositor:  comp,
		ProcSource:  netlinkSensor,
		PowerSource: powerSensor,
		Logger:      logger,
	})
	if err != nil {
		return err
	}

	handler := &daemonIPCHandler{
		cfgPath: *cfgPath,
		disp:    disp,
		logger:  logger,
	}
	ipcSrv, err := ipc.NewServer(socketPath, handler, logger)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Graceful shutdown on SIGINT/SIGTERM; live config reload on SIGHUP (systemd ExecReload).
	termCh := make(chan os.Signal, 2)
	signal.Notify(termCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(termCh)

	hupCh := make(chan os.Signal, 2)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := disp.Run(ctx); err != nil {
			errCh <- fmt.Errorf("dispatcher: %w", err)
			cancel()
		}
	}()

	// Wait for initial cold-start scan before exposing the control socket.
	select {
	case <-disp.Ready():
	case err := <-errCh:
		cancel()
		wg.Wait()
		return err
	case sig := <-termCh:
		logger.Info("received signal during startup, shutting down", "signal", sig.String())
		cancel()
		wg.Wait()
		return nil
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := ipcSrv.Serve(ctx); err != nil {
			errCh <- fmt.Errorf("ipc server: %w", err)
			cancel()
		}
	}()

	var runErr error
	for {
		select {
		case sig := <-termCh:
			logger.Info("received shutdown signal, reverting RT workloads before compositor restore", "signal", sig.String())
			cancel()
			wg.Wait()
			return runErr

		case <-hupCh:
			logger.Info("received SIGHUP, reloading configuration")
			reloadCtx, reloadCancel := context.WithTimeout(ctx, 10*time.Second)
			res, err := handler.Reload(reloadCtx, "")
			reloadCancel()
			if err != nil {
				logger.Error("SIGHUP reload failed; keeping previous configuration", "error", err)
			} else {
				logger.Info("SIGHUP reload succeeded", "path", res.ConfigPath, "profiles", res.ProfilesLoaded)
			}

		case err := <-errCh:
			runErr = err
			cancel()
			wg.Wait()
			return runErr
		}
	}
}

// --- IPC Client Commands ---

func runStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	sock := fs.String("socket", config.DefaultSocketPath, "path to daemon Unix control socket")
	asJSON := fs.Bool("json", false, "output status as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st, err := ipc.NewClient(*sock).Status(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(st)
	}

	fmt.Printf("Power profile    : %s (sensor_enabled=%v)\n", st.PowerProfile, st.PowerProfilesEnabled)
	fmt.Printf("Compositor stack : %s (boosted=%v, maxRT=%d, compPrio=%d, xwayPrio=%d, tids=%d)\n",
		st.CompositorStack,
		st.Compositor.Boosted,
		st.Compositor.CurrentMaxRT,
		st.Compositor.CompositorPrio,
		st.Compositor.XWaylandPrio,
		st.Compositor.BoostedTIDCount,
	)
	fmt.Printf("Active tags      : %s\n", formatListOrNone(st.ActiveTags))
	fmt.Printf("Resync count     : %d\n", st.ResyncCount)
	fmt.Printf("Managed procs    : %d\n", len(st.Managed))
	for _, w := range st.Managed {
		warmupTag := ""
		if w.Contract.IsRTWarmup() {
			warmupTag = " [rt_warmup]"
		}
		fmt.Printf("  PID %-6d %-16s profile=%-12s -> %s%s (threads=%d updated=%d protected=%d)\n",
			w.PID,
			w.Identity.Comm,
			w.Contract.ProfileName,
			w.Contract.Policy().String(),
			warmupTag,
			w.LastResult.TotalThreads,
			w.LastResult.UpdatedThreads,
			w.LastResult.SkippedProtected,
		)
	}
	printWarnings(st.Warnings)
	return nil
}

func runInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	sock := fs.String("socket", config.DefaultSocketPath, "path to daemon Unix control socket")
	pidFlag := fs.Int("pid", 0, "PID to inspect")
	asJSON := fs.Bool("json", false, "output inspection result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	pid := *pidFlag
	if pid == 0 && fs.NArg() > 0 {
		parsed, err := strconv.Atoi(fs.Arg(0))
		if err != nil {
			return fmt.Errorf("invalid pid %q: %w", fs.Arg(0), err)
		}
		pid = parsed
	}
	if pid <= 0 {
		return errors.New("inspect requires a positive --pid <PID> (or positional <PID>)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := ipc.NewClient(*sock).Inspect(ctx, pid)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(res)
	}

	fmt.Printf("PID      : %d\n", res.PID)
	fmt.Printf("Comm     : %s\n", res.Identity.Comm)
	fmt.Printf("Exe      : %s\n", res.Identity.Exe)
	fmt.Printf("Cmdline  : %s\n", res.Identity.Cmdline)
	fmt.Printf("Matched  : %v\n", res.Matched)
	if !res.Matched {
		return nil
	}
	fmt.Printf("Profile  : %s (managed=%v)\n", res.ProfileName, res.Managed)
	if res.Contract != nil {
		fmt.Printf("Contract : %s (comp_boost=%v, mode=%s)\n",
			res.Contract.Policy().String(),
			res.Contract.CompositorBoost,
			res.Contract.WorkerMode,
		)
		for _, step := range res.Contract.Trace {
			if step.Reason != "" {
				fmt.Printf("  [%s] %s (%s)\n", step.Stage, step.Summary, step.Reason)
			} else {
				fmt.Printf("  [%s] %s\n", step.Stage, step.Summary)
			}
		}
	}
	return nil
}

func runReload(args []string) error {
	fs := flag.NewFlagSet("reload", flag.ContinueOnError)
	sock := fs.String("socket", config.DefaultSocketPath, "path to daemon Unix control socket")
	cfgPath := fs.String("config", "", "optional path to config.hjson (uses daemon's current path if empty)")
	asJSON := fs.Bool("json", false, "output reload result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	res, err := ipc.NewClient(*sock).Reload(ctx, *cfgPath)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(res)
	}
	fmt.Printf("Reloaded %s (%d profiles active)\n", res.ConfigPath, res.ProfilesLoaded)
	printWarnings(res.Warnings)
	return nil
}

func runOverride(args []string) error {
	fs := flag.NewFlagSet("override", flag.ContinueOnError)
	sock := fs.String("socket", config.DefaultSocketPath, "path to daemon Unix control socket")
	target := fs.String("target", "", "profile name or pid:<N> (or numeric PID)")
	pidFlag := fs.Int("pid", 0, "shorthand for --target pid:<N>")
	schedStr := fs.String("scheduler", "", "scheduler policy (OTHER, FIFO, RR, BATCH, IDLE)")
	prio := fs.Int("priority", 0, "RT priority [1..99] for FIFO/RR")
	niceStr := fs.String("nice", "", "nice value [-20..19] for OTHER/BATCH")
	affinityStr := fs.String("affinity", "", "semantic affinity role (all, p_cores_all, p_cores_phys, e_cores)")
	clearFlag := fs.Bool("clear", false, "clear manual override for target")
	asJSON := fs.Bool("json", false, "output override result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedTarget := strings.TrimSpace(*target)
	if *pidFlag > 0 {
		resolvedTarget = "pid:" + strconv.Itoa(*pidFlag)
	} else if resolvedTarget != "" {
		if n, err := strconv.Atoi(resolvedTarget); err == nil && n > 0 {
			resolvedTarget = "pid:" + strconv.Itoa(n)
		}
	}
	if resolvedTarget == "" {
		return errors.New("override requires --target <profile|pid:N> or --pid <N>")
	}

	var pol *config.Policy
	if !*clearFlag {
		p := config.Policy{}
		if strings.TrimSpace(*schedStr) != "" {
			norm, err := config.NormalizeScheduler(*schedStr)
			if err != nil {
				return err
			}
			p.Scheduler = norm
		}
		if *prio != 0 {
			if !p.Scheduler.IsRT() {
				return errors.New("--priority requires --scheduler FIFO or RR")
			}
			if *prio < 1 || *prio > 99 {
				return fmt.Errorf("--priority must be in [1..99], got %d", *prio)
			}
			p.Priority = *prio
		}
		if strings.TrimSpace(*niceStr) != "" {
			n, err := strconv.Atoi(strings.TrimSpace(*niceStr))
			if err != nil || n < -20 || n > 19 {
				return fmt.Errorf("invalid --nice %q (must be in [-20..19])", *niceStr)
			}
			p.Nice = &n
		}
		if strings.TrimSpace(*affinityStr) != "" {
			role := topology.Role(strings.TrimSpace(*affinityStr))
			if !topology.IsValidRole(role) {
				return fmt.Errorf("invalid --affinity role %q", *affinityStr)
			}
			p.Affinity = role
		}
		if p.Scheduler == "" && p.Nice == nil && p.Affinity == "" {
			return errors.New("specify at least one of --scheduler, --nice, --affinity, or --clear")
		}
		pol = &p
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := ipc.NewClient(*sock).Override(ctx, resolvedTarget, pol, *clearFlag)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(res)
	}
	if res.Cleared {
		fmt.Printf("Cleared manual override for %s\n", res.Target)
	} else {
		fmt.Printf("Applied manual override for %s: %s\n", res.Target, res.Policy.String())
		printWarnings(res.Warnings)
	}
	return nil
}

func newLogger(levelStr string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(strings.TrimSpace(levelStr)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func runProfile(args []string) error {
	if len(args) < 1 {
		return errors.New("usage: unfaird profile <list|show> [flags]")
	}
	sub := args[0]
	subArgs := args[1:]

	switch sub {
	case "list":
		fs := flag.NewFlagSet("profile list", flag.ContinueOnError)
		cfgPath := fs.String("config", defaultConfigPath, "path to config.hjson")
		asJSON := fs.Bool("json", false, "output profile list as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(cfg.AvailableProfiles)
		}
		fmt.Printf("Config   : %s\n", cfg.ConfigPath)
		fmt.Printf("Profiles : %d available (%d enabled)\n", len(cfg.AvailableProfiles), len(cfg.Profiles))
		for _, p := range cfg.AvailableProfiles {
			state := "disabled"
			if p.Enabled {
				state = "enabled"
			}
			src := "default"
			if p.HasDefault && p.HasUser {
				src = "default+user"
			} else if p.HasUser {
				src = "user"
			}
			if p.Description != "" {
				fmt.Printf("  %-14s [%-8s] (%-12s)  %s\n", p.Name, state, src, p.Description)
			} else {
				fmt.Printf("  %-14s [%-8s] (%-12s)\n", p.Name, state, src)
			}
		}
		printWarnings(cfg.Warnings)
		return nil

	case "show":
		fs := flag.NewFlagSet("profile show", flag.ContinueOnError)
		cfgPath := fs.String("config", defaultConfigPath, "path to config.hjson")
		asJSON := fs.Bool("json", false, "output merged profile as JSON")
		if err := fs.Parse(subArgs); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: unfaird profile show [--config ...] [--json] <profile_name>")
		}
		name := fs.Arg(0)
		cfg, err := config.Load(*cfgPath)
		if err != nil {
			return err
		}
		prof, err := config.LoadProfileByName(cfg, name)
		if err != nil {
			return err
		}
		if *asJSON {
			return printJSON(prof)
		}
		fmt.Printf("Profile       : %s\n", prof.Name)
		if prof.Description != "" {
			fmt.Printf("Description   : %s\n", prof.Description)
		}
		fmt.Printf("Default file  : %s\n", emptyOrNone(prof.DefaultFile))
		fmt.Printf("User override : %s\n", emptyOrNone(prof.UserFile))
		fmt.Printf("Worker mode   : %s (debounce=%dms, resync=%dms, rt_delay=%dms)\n",
			prof.WorkerMode, prof.DebounceMS, prof.ResyncMS, prof.RTDelayMS)
		fmt.Printf("Tags          : %s\n", formatListOrNone(prof.Tags))
		fmt.Printf("General       : %s\n", prof.General.String())
		fmt.Printf("Power plans   :\n")
		printPlanLine("power-saver", prof.PowerPlans.PowerSaver)
		printPlanLine("balanced", prof.PowerPlans.Balanced)
		printPlanLine("performance", prof.PowerPlans.Performance)
		fmt.Printf("Threads (%d)  :\n", len(prof.Threads))
		for i, tr := range prof.Threads {
			label := tr.Label
			if label == "" {
				label = fmt.Sprintf("rule#%d", i)
			}
			extra := ""
			if tr.EffectiveAction() == config.ThreadActionApply && tr.Policy != nil {
				extra = " -> " + tr.Policy.String()
			}
			fmt.Printf("  [%s] %-7s %s (%s)%s\n", tr.EffectiveCategory(), tr.EffectiveAction(), label, formatThreadMatch(tr.Match), extra)
		}
		if len(prof.FieldSources) > 0 {
			keys := make([]string, 0, len(prof.FieldSources))
			for k := range prof.FieldSources {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			fmt.Printf("Field sources :\n")
			for _, k := range keys {
				fmt.Printf("  %-32s : %s\n", k, prof.FieldSources[k])
			}
		}
		printWarnings(prof.Warnings)
		return nil

	default:
		return fmt.Errorf("unknown profile subcommand %q (expected list or show)", sub)
	}
}

func printPlanLine(plan string, p *config.Policy) {
	if p == nil {
		fmt.Printf("  %-12s : (inherits general)\n", plan)
		return
	}
	var parts []string
	if p.Scheduler != "" {
		parts = append(parts, string(p.Scheduler))
	}
	if p.Priority != 0 {
		parts = append(parts, fmt.Sprintf("prio=%d", p.Priority))
	}
	if p.Nice != nil {
		parts = append(parts, fmt.Sprintf("nice=%d", *p.Nice))
	}
	if p.Affinity != "" {
		parts = append(parts, fmt.Sprintf("affinity=%s", p.Affinity))
	}
	if p.CompositorBoost != nil {
		parts = append(parts, fmt.Sprintf("comp_boost=%v", *p.CompositorBoost))
	}
	fmt.Printf("  %-12s : %s\n", plan, strings.Join(parts, " "))
}

func formatThreadMatch(m config.ThreadMatch) string {
	var parts []string
	if m.Scheduler != "" {
		parts = append(parts, string(m.Scheduler))
	}
	if m.Priority != nil {
		parts = append(parts, fmt.Sprintf("prio=%d", *m.Priority))
	}
	if m.MinPriority != nil {
		parts = append(parts, fmt.Sprintf("prio>=%d", *m.MinPriority))
	}
	if m.Nice != nil {
		parts = append(parts, fmt.Sprintf("nice=%d", *m.Nice))
	}
	if m.CommRegex != "" {
		parts = append(parts, fmt.Sprintf("comm~%q", m.CommRegex))
	}
	return strings.Join(parts, " ")
}

func emptyOrNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "none"
	}
	return s
}

func printWarnings(warnings []config.ConfigWarning) {
	if len(warnings) == 0 {
		return
	}
	fmt.Printf("\nWarnings (%d):\n", len(warnings))
	for _, w := range warnings {
		fmt.Printf("  WARN %s\n", w.String())
	}
}

func formatListOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}
