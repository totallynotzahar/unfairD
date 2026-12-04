package ui

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
	"github.com/totallynotzahar/unfairD/internal/doctor"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

// Options controls terminal formatting for CLI dashboard views.
type Options struct {
	Color bool
	Width int
}

// DefaultOptions detects whether stdout is an interactive TTY (respecting NO_COLOR)
// and queries terminal width via TIOCGWINSZ.
func DefaultOptions(noColor bool) Options {
	isTTY := isTerminal(os.Stdout)
	color := isTTY && !noColor && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
	width := 96
	if isTTY {
		if ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col >= 64 {
			width = int(ws.Col)
			if width > 132 {
				width = 132
			}
		}
	}
	return Options{
		Color: color,
		Width: width,
	}
}

func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// ANSI color palette (minimal, clean, readable on dark and light terminals).
const (
	ansiReset   = "\x1b[0m"
	ansiBold    = "\x1b[1m"
	ansiDim     = "\x1b[2m"
	ansiRed     = "\x1b[31m"
	ansiGreen   = "\x1b[32m"
	ansiYellow  = "\x1b[33m"
	ansiBlue    = "\x1b[34m"
	ansiMagenta = "\x1b[35m"
	ansiCyan    = "\x1b[36m"
	ansiBRed    = "\x1b[91m"
	ansiBGreen  = "\x1b[92m"
	ansiBYellow = "\x1b[93m"
	ansiBCyan   = "\x1b[96m"
	ansiBMag    = "\x1b[95m"
)

type styler struct {
	color bool
	width int
}

func newStyler(opts Options) styler {
	w := opts.Width
	if w < 68 {
		w = 88
	}
	return styler{color: opts.Color, width: w}
}

func (s styler) paint(code, text string) string {
	if !s.color || code == "" {
		return text
	}
	return code + text + ansiReset
}

func (s styler) bold(t string) string    { return s.paint(ansiBold, t) }
func (s styler) dim(t string) string     { return s.paint(ansiDim, t) }
func (s styler) cyan(t string) string    { return s.paint(ansiBCyan, t) }
func (s styler) green(t string) string   { return s.paint(ansiBGreen, t) }
func (s styler) yellow(t string) string  { return s.paint(ansiBYellow, t) }
func (s styler) red(t string) string     { return s.paint(ansiBRed, t) }
func (s styler) magenta(t string) string { return s.paint(ansiBMag, t) }
func (s styler) blue(t string) string    { return s.paint(ansiBlue, t) }

func (s styler) powerBadge(profile string, sensorEnabled bool) string {
	up := strings.ToUpper(strings.TrimSpace(profile))
	if up == "" {
		up = "UNKNOWN"
	}
	suffix := ""
	if !sensorEnabled {
		suffix = " (sensor off)"
	}
	switch strings.ToLower(strings.TrimSpace(profile)) {
	case "performance":
		return s.paint(ansiBold+ansiBRed, "⚡ "+up) + s.dim(suffix)
	case "balanced":
		return s.paint(ansiBold+ansiBCyan, "● "+up) + s.dim(suffix)
	case "power-saver":
		return s.paint(ansiBold+ansiBGreen, "🍃 "+up) + s.dim(suffix)
	case "disabled":
		return s.paint(ansiBold+ansiBYellow, "○ GENERAL ONLY") + s.dim(" (power sensor disabled)")
	default:
		return s.paint(ansiBold+ansiBYellow, "? "+up) + s.dim(suffix)
	}
}

func (s styler) policyBadge(text string) string {
	up := strings.ToUpper(text)
	switch {
	case strings.HasPrefix(up, "FIFO") || strings.HasPrefix(up, "RR"):
		return s.paint(ansiBold+ansiBMag, text)
	case strings.Contains(text, "native") || strings.Contains(text, "protected") || strings.Contains(text, "untouched"):
		return s.paint(ansiBYellow, text)
	case strings.HasPrefix(up, "OTHER"):
		return s.paint(ansiBCyan, text)
	case strings.HasPrefix(up, "BATCH") || strings.HasPrefix(up, "IDLE"):
		return s.dim(text)
	default:
		return text
	}
}

func (s styler) boxTop(w io.Writer, title string) {
	inner := s.width - 2
	if title == "" {
		fmt.Fprintf(w, "%s\n", s.paint(ansiCyan, "╭"+strings.Repeat("─", inner)+"╮"))
		return
	}
	label := " " + title + " "
	labelLen := utf8.RuneCountInString(label)
	rem := inner - 1 - labelLen
	if rem < 1 {
		rem = 1
	}
	fmt.Fprintf(w, "%s%s%s\n",
		s.paint(ansiCyan, "╭─"),
		s.paint(ansiBold+ansiBCyan, label),
		s.paint(ansiCyan, strings.Repeat("─", rem)+"╮"),
	)
}

func (s styler) boxLine(w io.Writer, content string) {
	inner := s.width - 4
	vis := visibleLen(content)
	pad := inner - vis
	if pad < 0 {
		pad = 0
	}
	fmt.Fprintf(w, "%s %s%s %s\n",
		s.paint(ansiCyan, "│"),
		content,
		strings.Repeat(" ", pad),
		s.paint(ansiCyan, "│"),
	)
}

func (s styler) boxSep(w io.Writer) {
	inner := s.width - 2
	fmt.Fprintf(w, "%s\n", s.paint(ansiCyan, "├"+strings.Repeat("─", inner)+"┤"))
}

func (s styler) boxBottom(w io.Writer) {
	inner := s.width - 2
	fmt.Fprintf(w, "%s\n", s.paint(ansiCyan, "╰"+strings.Repeat("─", inner)+"╯"))
}

// visibleLen calculates printable rune width excluding ANSI SGR escape sequences.
func visibleLen(str string) int {
	n := 0
	inEsc := false
	for i := 0; i < len(str); {
		if str[i] == '\x1b' {
			inEsc = true
			i++
			continue
		}
		if inEsc {
			if (str[i] >= 'A' && str[i] <= 'Z') || (str[i] >= 'a' && str[i] <= 'z') {
				inEsc = false
			}
			i++
			continue
		}
		_, size := utf8.DecodeRuneInString(str[i:])
		n++
		i += size
	}
	return n
}

func padRightVisible(str string, width int) string {
	vis := visibleLen(str)
	if vis >= width {
		return str
	}
	return str + strings.Repeat(" ", width-vis)
}

func truncate(str string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(str) <= maxRunes {
		return str
	}
	runes := []rune(str)
	if maxRunes <= 1 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-1]) + "…"
}

// RenderStatus renders the live daemon status dashboard in a btop/wifite-inspired panel layout.
func RenderStatus(w io.Writer, st dispatcher.DaemonStatus, version string, opts Options) {
	s := newStyler(opts)

	title := fmt.Sprintf("unfairD %s  •  LIVE STATUS", version)
	if st.Paused {
		title = fmt.Sprintf("unfairD %s  •  PAUSED", version)
	}
	s.boxTop(w, title)

	if st.Paused {
		since := ""
		if st.PausedSince != nil && !st.PausedSince.IsZero() {
			since = " since " + st.PausedSince.Local().Format("15:04:05")
		}
		s.boxLine(w, fmt.Sprintf("%-14s %s %s",
			s.dim("State:"),
			s.paint(ansiBold+ansiBYellow, "⏸ PAUSED"+since),
			s.dim("(tweaks reverted; run `unfaird resume`)"),
		))
	}

	powerStr := s.powerBadge(st.PowerProfile, st.PowerProfilesEnabled)
	s.boxLine(w, fmt.Sprintf("%-14s %s    %s %s",
		s.dim("Power Plan:"),
		powerStr,
		s.dim("Time:"),
		s.dim(time.Now().Format("15:04:05")),
	))

	compLine, xwayLine := formatCompositorStatusLines(s, st)
	s.boxLine(w, fmt.Sprintf("%-14s %s", s.dim("Compositor:"), compLine))
	if xwayLine != "" {
		s.boxLine(w, fmt.Sprintf("%-14s %s", s.dim("XWayland:"), xwayLine))
	}

	tagsStr := s.dim("none")
	if len(st.ActiveTags) > 0 {
		tagsStr = s.cyan(strings.Join(st.ActiveTags, ", "))
	}
	s.boxLine(w, fmt.Sprintf("%-14s %s    %s %d    %s %d",
		s.dim("Active Tags:"),
		tagsStr,
		s.dim("Managed:"),
		len(st.Managed),
		s.dim("Resyncs:"),
		st.ResyncCount,
	))
	s.boxBottom(w)

	// Managed processes panel
	s.boxTop(w, fmt.Sprintf("MANAGED PROCESSES (%d)", len(st.Managed)))
	if len(st.Managed) == 0 {
		if st.Paused {
			s.boxLine(w, s.yellow("Daemon is paused — all managed scheduling tweaks have been reverted."))
		} else {
			s.boxLine(w, s.dim("No matched processes currently running. Waiting on Netlink CN_IDX_PROC (0% polling)..."))
		}
	} else {
		for idx, proc := range st.Managed {
			if idx > 0 {
				s.boxSep(w)
			}
			warmupTag := ""
			if proc.Contract.IsRTWarmup() {
				warmupTag = " " + s.paint(ansiBold+ansiBYellow, "[RT WARMUP]")
			}
			rtTag := ""
			if proc.Contract.HasRT() {
				rtTag = " " + s.paint(ansiBold+ansiBMag, fmt.Sprintf("[RT≤%d]", proc.Contract.MaxRT()))
			}
			gamemodeTag := ""
			if hasProcessWarning(proc.Warnings, config.WarnGamemodeDetected) {
				gamemodeTag = " " + s.paint(ansiBold+ansiBYellow, "[!gamemoded]")
			}
			displayTag := formatDisplayBadge(s, proc.DisplayProtocol)
			header := fmt.Sprintf("%s %-6d  %s  %s %s%s%s%s%s",
				s.dim("PID"),
				proc.PID,
				s.bold(truncate(proc.Identity.Comm, 18)),
				s.cyan("["+proc.Contract.ProfileName+"]"),
				s.dim("("+string(proc.Contract.WorkerMode)+")"),
				displayTag,
				rtTag,
				warmupTag,
				gamemodeTag,
			)
			s.boxLine(w, header)

			summary := fmt.Sprintf("  %s %s   %s %d  %s %d  %s %d",
				s.dim("Baseline:"),
				s.policyBadge(proc.Contract.Policy().String()),
				s.dim("Threads:"), proc.LastResult.TotalThreads,
				s.dim("Updated:"), proc.LastResult.UpdatedThreads,
				s.dim("Protected:"), proc.LastResult.SkippedProtected,
			)
			s.boxLine(w, summary)

			for _, pw := range proc.Warnings {
				s.boxLine(w, "  "+s.paint(ansiBold+ansiBYellow, "WARN:")+" "+s.yellow(truncate(pw.Message, s.width-14)))
			}

			if proc.LastErr != "" {
				s.boxLine(w, "  "+s.red("Last error: "+truncate(proc.LastErr, s.width-20)))
			}

			// Per-group breakdown tree
			if len(proc.LastResult.Groups) > 0 {
				for gi, g := range proc.LastResult.Groups {
					branch := "├─"
					if gi == len(proc.LastResult.Groups)-1 {
						branch = "└─"
					}
					kindTag := formatGroupKindBadge(s, g.Kind)
					line := fmt.Sprintf("  %s %s %-15s %s  %s",
						s.dim(branch),
						kindTag,
						truncate(g.Name, 15),
						s.bold(fmt.Sprintf("×%-3d", g.Count)),
						s.policyBadge(g.Policy),
					)
					s.boxLine(w, line)
				}
			}
		}
	}
	s.boxBottom(w)

	renderWarningsBox(w, st.Warnings, s)
}

func formatCompositorStatusLines(s styler, st dispatcher.DaemonStatus) (compLine, xwayLine string) {
	stack := st.CompositorStack
	if stack == "" {
		stack = string(st.Compositor.Stack)
	}
	if stack == "" {
		stack = "none"
	}

	sched := st.Compositor.Scheduler
	if sched == "" {
		sched = config.SchedRR
	}

	if !st.Compositor.Boosted {
		compLine = fmt.Sprintf("%s  %s", s.bold(stack), s.green("IDLE (native priorities)"))
		if stack == "wayland" {
			xwayLine = s.dim("OFF (native priorities)")
		}
		return compLine, xwayLine
	}

	modeStr := fmt.Sprintf("maxRT=%d", st.Compositor.CurrentMaxRT)
	if st.Compositor.CurrentMaxRT == 0 {
		modeStr = "non-RT"
	}

	compTIDs := st.Compositor.CompositorTIDCount
	if compTIDs == 0 && !st.Compositor.XWaylandBoosted {
		compTIDs = st.Compositor.BoostedTIDCount
	}
	compCountStr := ""
	if compTIDs > 0 {
		compCountStr = fmt.Sprintf(", %d TIDs", compTIDs)
	}

	switch stack {
	case "wayland":
		compLine = fmt.Sprintf("%s  %s",
			s.bold(stack),
			s.paint(ansiBold+ansiBMag, fmt.Sprintf("BOOSTED (%s → %s %d%s)",
				modeStr, sched, st.Compositor.CompositorPrio, compCountStr,
			)),
		)
		if st.Compositor.XWaylandBoosted {
			xwayCountStr := ""
			if st.Compositor.XWaylandTIDCount > 0 {
				xwayCountStr = fmt.Sprintf(", %d TIDs", st.Compositor.XWaylandTIDCount)
			}
			xwayLine = s.paint(ansiBold+ansiBYellow, fmt.Sprintf("BOOSTED (%s %d%s)",
				sched, st.Compositor.XWaylandPrio, xwayCountStr,
			))
		} else {
			xwayLine = s.green("OFF (untouched — native Wayland only)")
		}
	case "x11":
		extra := ""
		if st.Compositor.XWaylandPrio > 0 {
			extra = fmt.Sprintf(", kwin_x11 %s %d", sched, st.Compositor.XWaylandPrio)
		}
		compLine = fmt.Sprintf("%s  %s",
			s.bold(stack),
			s.paint(ansiBold+ansiBMag, fmt.Sprintf("BOOSTED (%s → Xorg %s %d%s, %d TIDs)",
				modeStr, sched, st.Compositor.CompositorPrio, extra, st.Compositor.BoostedTIDCount,
			)),
		)
	default:
		compLine = fmt.Sprintf("%s  %s",
			s.bold(stack),
			s.paint(ansiBold+ansiBMag, fmt.Sprintf("BOOSTED (%s → %s %d, %d TIDs)",
				modeStr, sched, st.Compositor.CompositorPrio, st.Compositor.BoostedTIDCount,
			)),
		)
	}
	return compLine, xwayLine
}

func formatDisplayBadge(s styler, proto config.DisplayProtocol) string {
	switch proto {
	case config.DisplayXWayland:
		return " " + s.yellow("[xwayland]")
	case config.DisplayWayland:
		return " " + s.dim("[wayland]")
	case config.DisplayX11:
		return " " + s.dim("[x11]")
	default:
		return ""
	}
}

func formatGroupKindBadge(s styler, kind string) string {
	switch kind {
	case "rule":
		return s.paint(ansiBold+ansiBCyan, "[RULE]")
	case "protected":
		return s.paint(ansiBold+ansiBYellow, "[PROT]")
	default:
		return s.dim("[BASE]")
	}
}

// RenderInspect renders detailed single-PID inspection, including optional live per-TID table.
func RenderInspect(w io.Writer, res dispatcher.InspectResult, opts Options) {
	s := newStyler(opts)

	title := fmt.Sprintf("PROCESS INSPECTION  •  PID %d", res.PID)
	if res.Paused {
		title += "  •  DAEMON PAUSED"
	}
	s.boxTop(w, title)
	s.boxLine(w, fmt.Sprintf("%-12s %s   %s %s",
		s.dim("Comm:"), s.bold(res.Identity.Comm),
		s.dim("Matched:"), formatBoolBadge(s, res.Matched),
	))
	if res.Paused {
		s.boxLine(w, s.yellow("Daemon is paused — resolved contract below shows what will apply on `unfaird resume`."))
	}
	if res.Identity.Exe != "" {
		s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Exe:"), truncate(res.Identity.Exe, s.width-18)))
	}
	if res.Identity.Cmdline != "" {
		s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Cmdline:"), truncate(res.Identity.Cmdline, s.width-18)))
	}
	for _, pw := range res.Warnings {
		s.boxLine(w, fmt.Sprintf("%s %s", s.paint(ansiBold+ansiBYellow, "WARN:"), s.yellow(truncate(pw.Message, s.width-12))))
		if pw.Source != "" {
			s.boxLine(w, fmt.Sprintf("  %s %s", s.dim("Detected via:"), s.dim(truncate(pw.Source, s.width-20))))
		}
	}
	if !res.Matched {
		s.boxBottom(w)
		return
	}

	s.boxLine(w, fmt.Sprintf("%-12s %s   %s %s",
		s.dim("Profile:"), s.cyan(res.ProfileName),
		s.dim("Managed:"), formatBoolBadge(s, res.Managed),
	))
	if res.Contract != nil {
		dispStr := "unknown"
		if res.DisplayProtocol != "" {
			dispStr = string(res.DisplayProtocol)
		}
		wlMode := res.Contract.Wayland
		if wlMode == "" {
			wlMode = config.WaylandAuto
		}
		s.boxLine(w, fmt.Sprintf("%-12s %s   %s %s   %s %d",
			s.dim("Baseline:"), s.policyBadge(res.Contract.Policy().String()),
			s.dim("Mode:"), s.bold(string(res.Contract.WorkerMode)),
			s.dim("MaxBoostRT:"), res.Contract.MaxBoostedRT(),
		))
		s.boxLine(w, fmt.Sprintf("%-12s %s (%s=%s)   %s %s",
			s.dim("Display:"), s.bold(dispStr),
			s.dim("wayland"), s.dim(string(wlMode)),
			s.dim("CompBoost:"), formatBoolBadge(s, res.Contract.NeedsCompositorBoost()),
		))
	}
	s.boxBottom(w)

	if res.ProfileMeta != nil && !res.ProfileMeta.IsEmpty() {
		renderProfileMetaBox(w, *res.ProfileMeta, s)
	}

	// Trace box
	if res.Contract != nil && len(res.Contract.Trace) > 0 {
		s.boxTop(w, "RESOLUTION TRACE")
		for _, step := range res.Contract.Trace {
			reason := ""
			if step.Reason != "" {
				reason = "  " + s.dim("("+truncate(step.Reason, 44)+")")
			}
			s.boxLine(w, fmt.Sprintf("%s %s%s",
				s.cyan(fmt.Sprintf("[%-20s]", truncate(step.Stage, 20))),
				s.policyBadge(step.Summary),
				reason,
			))
		}
		s.boxBottom(w)
	}

	// Group summary (from live worker or computed from Threads)
	var groups []enforcer.ThreadGroupStat
	if res.Worker != nil && len(res.Worker.LastResult.Groups) > 0 {
		groups = res.Worker.LastResult.Groups
	} else if len(res.Threads) > 0 {
		groups = summarizeThreadInspections(res.Threads)
	}
	if len(groups) > 0 {
		s.boxTop(w, "THREAD GROUPS SUMMARY")
		for _, g := range groups {
			s.boxLine(w, fmt.Sprintf("%s %-16s %s  %s",
				formatGroupKindBadge(s, g.Kind),
				truncate(g.Name, 16),
				s.bold(fmt.Sprintf("×%-3d", g.Count)),
				s.policyBadge(g.Policy),
			))
		}
		s.boxBottom(w)
	}

	// Live per-thread table
	if len(res.Threads) > 0 {
		renderThreadsTable(w, res.Threads, s)
	}
}

func renderThreadsTable(w io.Writer, rows []enforcer.ThreadInspection, s styler) {
	s.boxTop(w, fmt.Sprintf("LIVE THREADS (%d)", len(rows)))
	hdr := fmt.Sprintf("%-7s %-1s %-16s %-11s %-10s %-14s %s",
		"TID", "M", "COMM", "CURRENT", "CPUS", "GROUP", "TARGET POLICY",
	)
	s.boxLine(w, s.bold(hdr))
	s.boxSep(w)
	for _, r := range rows {
		mainMark := " "
		if r.IsMain {
			mainMark = s.paint(ansiBold+ansiBGreen, "*")
		}
		curStr := formatCurrentSched(r.CurrentSched, r.CurrentPrio, r.CurrentNice)
		cpuStr := "-"
		if len(r.CurrentCPUs) > 0 {
			cpuStr = topology.FormatCPUList(r.CurrentCPUs)
		}
		grpLabel := r.Group
		switch r.GroupKind {
		case "protected":
			grpLabel = s.yellow(truncate(r.Group, 14))
		case "rule":
			grpLabel = s.cyan(truncate(r.Group, 14))
		default:
			grpLabel = s.dim(truncate(r.Group, 14))
		}

		line := fmt.Sprintf("%-7d %s %-16s %s %-10s %s %s",
			r.TID,
			mainMark,
			truncate(r.Comm, 16),
			padRightVisible(s.policyBadge(curStr), 11),
			truncate(cpuStr, 10),
			padRightVisible(grpLabel, 14),
			s.policyBadge(truncate(r.TargetPolicy, s.width-68)),
		)
		s.boxLine(w, line)
	}
	s.boxBottom(w)
}

func formatCurrentSched(sched config.Scheduler, prio, nice int) string {
	switch {
	case sched.IsRT():
		return fmt.Sprintf("%s %d", sched, prio)
	case sched == config.SchedOther || sched == config.SchedBatch:
		return fmt.Sprintf("%s %d", sched, nice)
	default:
		return string(sched)
	}
}

func summarizeThreadInspections(rows []enforcer.ThreadInspection) []enforcer.ThreadGroupStat {
	type key struct {
		kind string
		name string
	}
	var order []key
	m := make(map[key]*enforcer.ThreadGroupStat)
	for _, r := range rows {
		k := key{kind: r.GroupKind, name: r.Group}
		if st, ok := m[k]; ok {
			st.Count++
			continue
		}
		order = append(order, k)
		m[k] = &enforcer.ThreadGroupStat{
			Name:   r.Group,
			Kind:   r.GroupKind,
			Action: r.Action,
			Policy: r.TargetPolicy,
			Count:  1,
		}
	}
	out := make([]enforcer.ThreadGroupStat, 0, len(order))
	for _, k := range order {
		out = append(out, *m[k])
	}
	return out
}

// RenderDryRun renders the standalone read-only dry-run report.
func RenderDryRun(w io.Writer, cfgPath string, activeProfiles int, report dispatcher.DryRunReport, opts Options) {
	s := newStyler(opts)

	s.boxTop(w, "unfairD  •  DRY-RUN (READ-ONLY)")
	s.boxLine(w, fmt.Sprintf("%-16s %s (%d active profiles)", s.dim("Config:"), truncate(cfgPath, s.width-44), activeProfiles))
	s.boxLine(w, fmt.Sprintf("%-16s %s", s.dim("Power Plan:"), s.powerBadge(report.PowerProfile, report.PowerProfilesEnabled)))
	boostDesc := "idle"
	if report.NeedCompositorBoost {
		if report.NeedXWaylandBoost {
			boostDesc = fmt.Sprintf("active (maxRT=%d, +Xwayland)", report.DesiredMaxRT)
		} else {
			boostDesc = fmt.Sprintf("active (maxRT=%d, Wayland only)", report.DesiredMaxRT)
		}
	}
	s.boxLine(w, fmt.Sprintf("%-16s %s    %s %s    %s %d",
		s.dim("Compositor:"), s.bold(report.CompositorStack),
		s.dim("Boost:"), s.bold(boostDesc),
		s.dim("Matched:"), len(report.Entries),
	))
	tagsStr := s.dim("none")
	if len(report.ActiveTags) > 0 {
		tagsStr = s.cyan(strings.Join(report.ActiveTags, ", "))
	}
	s.boxLine(w, fmt.Sprintf("%-16s %s", s.dim("Active Tags:"), tagsStr))
	s.boxBottom(w)

	if len(report.Entries) > 0 {
		s.boxTop(w, fmt.Sprintf("MATCHED PROCESSES (%d)", len(report.Entries)))
		for idx, entry := range report.Entries {
			if idx > 0 {
				s.boxSep(w)
			}
			gamemodeTag := ""
			if hasProcessWarning(entry.Warnings, config.WarnGamemodeDetected) {
				gamemodeTag = " " + s.paint(ansiBold+ansiBYellow, "[!gamemoded]")
			}
			displayTag := formatDisplayBadge(s, entry.DisplayProtocol)
			s.boxLine(w, fmt.Sprintf("%s %-6d  %s  %s  %s%s  %s%s",
				s.dim("PID"), entry.PID,
				s.bold(truncate(entry.Identity.Comm, 18)),
				s.cyan("["+entry.Contract.ProfileName+"]"),
				s.dim("("+string(entry.Contract.WorkerMode)+")"),
				displayTag,
				s.policyBadge(entry.Contract.Policy().String()),
				gamemodeTag,
			))
			for _, pw := range entry.Warnings {
				s.boxLine(w, "  "+s.paint(ansiBold+ansiBYellow, "WARN:")+" "+s.yellow(truncate(pw.Message, s.width-14)))
			}
			for _, step := range entry.Contract.Trace {
				reason := ""
				if step.Reason != "" {
					reason = " " + s.dim("("+truncate(step.Reason, 40)+")")
				}
				s.boxLine(w, fmt.Sprintf("  %s %s%s",
					s.dim("["+step.Stage+"]"),
					s.policyBadge(step.Summary),
					reason,
				))
			}
			if len(entry.Threads) > 0 {
				for _, g := range summarizeThreadInspections(entry.Threads) {
					s.boxLine(w, fmt.Sprintf("  %s %-15s %s %s",
						formatGroupKindBadge(s, g.Kind),
						truncate(g.Name, 15),
						s.bold(fmt.Sprintf("×%-3d", g.Count)),
						s.policyBadge(g.Policy),
					))
				}
			}
		}
		s.boxBottom(w)

		for _, entry := range report.Entries {
			if len(entry.Threads) > 0 {
				renderThreadsTable(w, entry.Threads, s)
			}
		}
	}

	renderWarningsBox(w, report.Warnings, s)
}

// RenderProfileList renders available profiles across defaults/ and user/.
func RenderProfileList(w io.Writer, cfgPath string, activeCount int, profiles []config.ProfileSummary, warnings []config.ConfigWarning, opts Options) {
	s := newStyler(opts)

	s.boxTop(w, fmt.Sprintf("PROFILES  •  %d available (%d enabled)", len(profiles), activeCount))
	s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Config:"), truncate(cfgPath, s.width-18)))
	s.boxSep(w)
	for _, p := range profiles {
		state := s.dim("[disabled]")
		if p.Enabled {
			state = s.green("[enabled] ")
		}
		src := s.dim("default     ")
		if p.HasDefault && p.HasUser {
			src = s.cyan("default+user")
		} else if p.HasUser {
			src = s.yellow("user        ")
		}
		riskStr := formatRiskPadded(s, p.Risk)
		desc := truncate(p.Description, s.width-56)
		s.boxLine(w, fmt.Sprintf("%-12s %s  %s  %s  %s", s.bold(truncate(p.Name, 12)), state, src, riskStr, desc))
	}
	s.boxBottom(w)

	renderWarningsBox(w, warnings, s)
}

// RenderProfileShow renders a single merged profile including thread_rules, protected_threads, and FieldSources.
func RenderProfileShow(w io.Writer, prof *config.Profile, opts Options) {
	s := newStyler(opts)

	s.boxTop(w, fmt.Sprintf("PROFILE  •  %s", prof.Name))
	if prof.Description != "" {
		s.boxLine(w, fmt.Sprintf("%-14s %s", s.dim("Description:"), truncate(prof.Description, s.width-20)))
	}
	s.boxLine(w, fmt.Sprintf("%-14s %s", s.dim("Default file:"), truncate(emptyOrNone(prof.DefaultFile), s.width-20)))
	s.boxLine(w, fmt.Sprintf("%-14s %s", s.dim("User file:"), truncate(emptyOrNone(prof.UserFile), s.width-20)))
	s.boxLine(w, fmt.Sprintf("%-14s %s (debounce=%dms, resync=%dms, rt_delay=%dms, wayland=%s)",
		s.dim("Worker:"), s.bold(string(prof.WorkerMode)), prof.DebounceMS, prof.ResyncMS, prof.RTDelayMS, prof.EffectiveWayland()))
	tags := "none"
	if len(prof.Tags) > 0 {
		tags = strings.Join(prof.Tags, ", ")
	}
	s.boxLine(w, fmt.Sprintf("%-14s %s", s.dim("Tags:"), s.cyan(tags)))
	s.boxSep(w)
	s.boxLine(w, fmt.Sprintf("%-14s %s", s.bold("General:"), s.policyBadge(prof.General.String())))
	s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("power-saver:"), formatPlanPatch(s, prof.PowerPlans.PowerSaver)))
	s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("balanced:"), formatPlanPatch(s, prof.PowerPlans.Balanced)))
	s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("performance:"), formatPlanPatch(s, prof.PowerPlans.Performance)))
	s.boxBottom(w)

	if !prof.Meta.IsEmpty() {
		renderProfileMetaBox(w, prof.Meta, s)
	}

	if len(prof.ThreadRules) > 0 {
		s.boxTop(w, fmt.Sprintf("THREAD RULES (%d)", len(prof.ThreadRules)))
		for i, tr := range prof.ThreadRules {
			if i > 0 {
				s.boxSep(w)
			}
			state := ""
			if !tr.IsEnabled() {
				state = " " + s.yellow("[DISABLED]")
			}
			s.boxLine(w, fmt.Sprintf("%s %s%s  %s",
				s.cyan(tr.DisplayName()),
				s.dim("["+string(tr.EffectiveAction())+"]"),
				state,
				s.dim(truncate(tr.Label, s.width-34)),
			))
			s.boxLine(w, fmt.Sprintf("  %s %s", s.dim("match:"), truncate(formatRuleMatchers(tr), s.width-16)))
			if g := tr.EffectiveGeneral(); g != nil {
				s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("general:"), s.policyBadge(g.String())))
			}
			if tr.PowerPlans.PowerSaver != nil {
				s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("power-saver:"), formatPlanPatch(s, tr.PowerPlans.PowerSaver)))
			}
			if tr.PowerPlans.Balanced != nil {
				s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("balanced:"), formatPlanPatch(s, tr.PowerPlans.Balanced)))
			}
			if tr.PowerPlans.Performance != nil {
				s.boxLine(w, fmt.Sprintf("  %-12s %s", s.dim("performance:"), formatPlanPatch(s, tr.PowerPlans.Performance)))
			}
		}
		s.boxBottom(w)
	}

	s.boxTop(w, fmt.Sprintf("PROTECTED THREADS (%d)", len(prof.ProtectedThreads)))
	if len(prof.ProtectedThreads) == 0 {
		s.boxLine(w, s.dim("none"))
	} else {
		for _, tr := range prof.ProtectedThreads {
			extra := ""
			if tr.EffectiveAction() == config.ThreadActionApply {
				if g := tr.EffectiveGeneral(); g != nil {
					extra = " -> " + s.policyBadge(g.String())
				}
			}
			s.boxLine(w, fmt.Sprintf("%s %-14s %-7s %s (%s)%s",
				s.yellow("[PROT]"),
				truncate(tr.DisplayName(), 14),
				string(tr.EffectiveAction()),
				truncate(tr.Label, 32),
				truncate(formatRuleMatchers(tr), 24),
				extra,
			))
		}
	}
	s.boxBottom(w)

	if len(prof.FieldSources) > 0 {
		keys := make([]string, 0, len(prof.FieldSources))
		for k := range prof.FieldSources {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		s.boxTop(w, "FIELD SOURCES")
		keyW := s.width - 18
		if keyW < 40 {
			keyW = 40
		}
		for _, k := range keys {
			src := prof.FieldSources[k]
			coloredSrc := src
			switch src {
			case "user":
				coloredSrc = s.cyan(src)
			case "fallback":
				coloredSrc = s.yellow(src)
			default:
				coloredSrc = s.dim(src)
			}
			s.boxLine(w, fmt.Sprintf("  %-*s %s", keyW, truncate(k, keyW), coloredSrc))
		}
		s.boxBottom(w)
	}

	renderWarningsBox(w, prof.Warnings, s)
}

// RenderTopology renders discovered CPU topology and semantic roles cleanly.
func RenderTopology(w io.Writer, topo *topology.Topology, opts Options) {
	s := newStyler(opts)
	s.boxTop(w, "CPU TOPOLOGY  •  SYSFS ROLES")
	s.boxLine(w, fmt.Sprintf("%-16s %s    %s %s",
		s.dim("Detection:"), s.bold(topo.DetectionMethod),
		s.dim("Hybrid CPU:"), formatBoolBadge(s, topo.Hybrid),
	))
	s.boxSep(w)
	s.boxLine(w, fmt.Sprintf("%-16s %-16s (%d CPUs)", s.cyan("all"), topology.FormatCPUList(topo.All), len(topo.All)))
	s.boxLine(w, fmt.Sprintf("%-16s %-16s (%d CPUs)", s.cyan("p_cores_all"), topology.FormatCPUList(topo.PCoresAll), len(topo.PCoresAll)))
	s.boxLine(w, fmt.Sprintf("%-16s %-16s (%d CPUs)", s.magenta("p_cores_phys"), topology.FormatCPUList(topo.PCoresPhys), len(topo.PCoresPhys)))
	if len(topo.ECores) > 0 {
		s.boxLine(w, fmt.Sprintf("%-16s %-16s (%d CPUs)", s.green("e_cores"), topology.FormatCPUList(topo.ECores), len(topo.ECores)))
	} else {
		s.boxLine(w, fmt.Sprintf("%-16s %s", s.green("e_cores"), s.dim("none (falls back to all)")))
	}
	for i, dom := range topo.L3Domains {
		s.boxLine(w, fmt.Sprintf("%-16s %s", s.dim(fmt.Sprintf("l3_domain[%d]", i)), topology.FormatCPUList(dom)))
	}
	s.boxBottom(w)
}

// RenderDoctor renders the read-only environment diagnostic report (`unfaird doctor`).
func RenderDoctor(w io.Writer, rep doctor.Report, opts Options) {
	s := newStyler(opts)

	title := fmt.Sprintf("unfairD %s  •  DOCTOR (READ-ONLY)", rep.Version)
	s.boxTop(w, title)
	s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Config:"), truncate(rep.ConfigPath, s.width-18)))
	s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Socket:"), truncate(rep.SocketPath, s.width-18)))
	s.boxSep(w)

	for _, c := range rep.Checks {
		badge := formatDoctorBadge(s, c.Status)
		maxSummary := s.width - 36
		if maxSummary < 24 {
			maxSummary = 24
		}
		lines := wrapText(c.Summary, maxSummary)
		first := ""
		if len(lines) > 0 {
			first = lines[0]
		}
		s.boxLine(w, fmt.Sprintf("%s %-23s %s", badge, s.bold(truncate(c.Name, 23)), first))
		for _, cont := range lines[1:] {
			s.boxLine(w, strings.Repeat(" ", 31)+cont)
		}
		if c.Detail != "" {
			for i, dline := range wrapText(c.Detail, s.width-16) {
				if i == 0 {
					s.boxLine(w, "  "+s.dim("detail: ")+dline)
				} else {
					s.boxLine(w, strings.Repeat(" ", 10)+dline)
				}
			}
		}
		if c.Hint != "" {
			for i, hline := range wrapText(c.Hint, s.width-14) {
				if i == 0 {
					s.boxLine(w, "  "+s.yellow("hint: ")+hline)
				} else {
					s.boxLine(w, strings.Repeat(" ", 8)+hline)
				}
			}
		}
	}

	s.boxSep(w)
	overall := formatDoctorBadge(s, rep.Summary.Overall)
	s.boxLine(w, fmt.Sprintf("Overall: %s   %s %d   %s %d   %s %d   %s %d",
		overall,
		s.green("ok:"), rep.Summary.OK,
		s.cyan("info:"), rep.Summary.Info,
		s.yellow("warn:"), rep.Summary.Warn,
		s.red("fail:"), rep.Summary.Fail,
	))
	s.boxBottom(w)
}

func formatDoctorBadge(s styler, sev doctor.Severity) string {
	switch sev {
	case doctor.StatusOK:
		return s.paint(ansiBold+ansiBGreen, "[OK]  ")
	case doctor.StatusInfo:
		return s.paint(ansiBold+ansiBCyan, "[INFO]")
	case doctor.StatusWarn:
		return s.paint(ansiBold+ansiBYellow, "[WARN]")
	case doctor.StatusFail:
		return s.paint(ansiBold+ansiBRed, "[FAIL]")
	default:
		return "[----]"
	}
}

func formatRiskBadge(s styler, r config.ProfileRisk) string {
	switch r {
	case config.RiskLow:
		return s.green("low")
	case config.RiskMedium:
		return s.yellow("medium")
	case config.RiskHigh:
		return s.paint(ansiBold+ansiBRed, "high")
	default:
		return s.dim("-")
	}
}

func formatRiskPadded(s styler, r config.ProfileRisk) string {
	switch r {
	case config.RiskLow:
		return s.green("low   ")
	case config.RiskMedium:
		return s.yellow("medium")
	case config.RiskHigh:
		return s.paint(ansiBold+ansiBRed, "high  ")
	default:
		return s.dim("-     ")
	}
}

func renderProfileMetaBox(w io.Writer, meta config.ProfileMeta, s styler) {
	s.boxTop(w, "PROFILE METADATA")
	maxVal := s.width - 18
	if maxVal < 32 {
		maxVal = 32
	}
	if meta.Risk != "" {
		s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Risk:"), formatRiskBadge(s, meta.Risk)))
	}
	if meta.Summary != "" {
		for i, line := range wrapText(meta.Summary, maxVal) {
			if i == 0 {
				s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Summary:"), line))
			} else {
				s.boxLine(w, strings.Repeat(" ", 13)+line)
			}
		}
	}
	if meta.Why != "" {
		for i, line := range wrapText(meta.Why, maxVal) {
			if i == 0 {
				s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Why:"), line))
			} else {
				s.boxLine(w, strings.Repeat(" ", 13)+line)
			}
		}
	}
	if len(meta.TestedOn) > 0 {
		for i, item := range meta.TestedOn {
			for j, line := range wrapText(item, maxVal-2) {
				if i == 0 && j == 0 {
					s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Tested on:"), "• "+line))
				} else if j == 0 {
					s.boxLine(w, strings.Repeat(" ", 13)+"• "+line)
				} else {
					s.boxLine(w, strings.Repeat(" ", 15)+line)
				}
			}
		}
	}
	if len(meta.Caveats) > 0 {
		for i, item := range meta.Caveats {
			for j, line := range wrapText(item, maxVal-2) {
				if i == 0 && j == 0 {
					s.boxLine(w, fmt.Sprintf("%-12s %s", s.dim("Caveats:"), s.yellow("• ")+line))
				} else if j == 0 {
					s.boxLine(w, strings.Repeat(" ", 13)+s.yellow("• ")+line)
				} else {
					s.boxLine(w, strings.Repeat(" ", 15)+line)
				}
			}
		}
	}
	s.boxBottom(w)
}

func wrapText(text string, maxWidth int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if maxWidth <= 10 || utf8.RuneCountInString(text) <= maxWidth {
		return []string{text}
	}
	words := strings.Fields(text)
	var lines []string
	cur := ""
	for _, word := range words {
		if cur == "" {
			if utf8.RuneCountInString(word) > maxWidth {
				lines = append(lines, truncate(word, maxWidth))
			} else {
				cur = word
			}
			continue
		}
		cand := cur + " " + word
		if utf8.RuneCountInString(cand) <= maxWidth {
			cur = cand
		} else {
			lines = append(lines, cur)
			if utf8.RuneCountInString(word) > maxWidth {
				lines = append(lines, truncate(word, maxWidth))
				cur = ""
			} else {
				cur = word
			}
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

func renderWarningsBox(w io.Writer, warnings []config.ConfigWarning, s styler) {
	if len(warnings) == 0 {
		return
	}
	s.boxTop(w, fmt.Sprintf("WARNINGS (%d)", len(warnings)))
	for _, warn := range warnings {
		s.boxLine(w, s.yellow("WARN ")+truncate(warn.String(), s.width-12))
	}
	s.boxBottom(w)
}

func hasProcessWarning(warnings []config.ProcessWarning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func formatBoolBadge(s styler, v bool) string {
	if v {
		return s.green("yes")
	}
	return s.dim("no")
}

func formatPlanPatch(s styler, p *config.Policy) string {
	if p == nil {
		return s.dim("(inherits general)")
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
	return s.policyBadge(strings.Join(parts, " "))
}

func formatRuleMatchers(tr config.ThreadRule) string {
	matchers := tr.Matchers()
	if len(matchers) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(matchers))
	for _, m := range matchers {
		parts = append(parts, formatSingleMatch(m))
	}
	return strings.Join(parts, " OR ")
}

func formatSingleMatch(m config.ThreadMatch) string {
	var parts []string
	if m.MainThread != nil {
		parts = append(parts, fmt.Sprintf("main_thread=%v", *m.MainThread))
	}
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
