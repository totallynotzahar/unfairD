package ananicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/totallynotzahar/unfairD/internal/config"
)

const (
	FilePrefix    = "99-unfaird-"
	FileSuffix    = ".rules"
	ManagedMarker = "# unfaird-managed: true"

	maxRegexExpansions = 16
)

// CompositorNames lists the Linux graphical compositor process names that unfairD's
// Compositor State Machine may boost and restore, so ananicy-cpp must not fight over them.
var CompositorNames = []string{
	"kwin_wayland",
	"kwin_wayland_wrapper",
	"kwin_x11",
	"Xwayland",
	"Xorg",
}

// RuleFile represents one generated /etc/ananicy.d/99-unfaird-<id>.rules override file.
type RuleFile struct {
	Filename   string   `json:"filename"`
	SourceID   string   `json:"source_id"`
	SourceFile string   `json:"source_file,omitempty"`
	Names      []string `json:"names"`
	Content    string   `json:"content"`
}

// SyncOptions configures how Sync writes and reloads ananicy-cpp override files.
type SyncOptions struct {
	RulesDir      string
	DryRun        bool
	QuietIfAbsent bool
	NoReload      bool
	ReloadFn      func() error
}

// SyncResult summarizes changes applied (or planned in DryRun) to RulesDir.
type SyncResult struct {
	RulesDir      string     `json:"rules_dir"`
	DirAbsent     bool       `json:"dir_absent,omitempty"`
	DryRun        bool       `json:"dry_run,omitempty"`
	Created       []string   `json:"created,omitempty"`
	Updated       []string   `json:"updated,omitempty"`
	Unchanged     []string   `json:"unchanged,omitempty"`
	Removed       []string   `json:"removed,omitempty"`
	Planned       []RuleFile `json:"planned,omitempty"`
	Reloaded      bool       `json:"reloaded"`
	ReloadSkipped string     `json:"reload_skipped,omitempty"`
}

// Changed reports whether Sync/Clean created, updated, or removed at least one file.
func (r SyncResult) Changed() bool {
	return len(r.Created) > 0 || len(r.Updated) > 0 || len(r.Removed) > 0
}

// Plan computes the deterministic set of ananicy-cpp no-op override files for cfg.
// If cfg.Ananicy.IsEnabled() is false, Plan returns an empty slice so Sync removes stale managed files.
func Plan(cfg *config.GlobalConfig) []RuleFile {
	if cfg == nil || !cfg.Ananicy.IsEnabled() {
		return nil
	}

	var files []RuleFile
	usedFilenames := make(map[string]struct{})

	if cfg.Compositor.IsEnabled() {
		names := dedupSort(CompositorNames)
		rf := RuleFile{
			Filename:   FilePrefix + "compositor" + FileSuffix,
			SourceID:   "compositor",
			SourceFile: cfg.ConfigPath,
			Names:      names,
		}
		rf.Content = renderRuleFile(rf, "compositors managed by unfairD Compositor State Machine")
		usedFilenames[rf.Filename] = struct{}{}
		files = append(files, rf)
	}

	// Sort profiles deterministically by name so output is stable regardless of PriorityOrder.
	profiles := slices.Clone(cfg.Profiles)
	slices.SortFunc(profiles, func(a, b *config.Profile) int {
		return strings.Compare(a.Name, b.Name)
	})

	for _, prof := range profiles {
		if !prof.IsEnabled() || !prof.AnanicySyncEnabled() {
			continue
		}
		var rawNames []string
		rawNames = append(rawNames, ExtractCommNames(prof.Match.CommRegex)...)
		rawNames = append(rawNames, prof.AnanicyNames...)
		names := dedupSort(rawNames)
		if len(names) == 0 {
			continue
		}

		slug := slugify(prof.Name)
		filename := uniqueFilename(slug, usedFilenames)
		usedFilenames[filename] = struct{}{}

		rf := RuleFile{
			Filename:   filename,
			SourceID:   "profile:" + prof.Name,
			SourceFile: prof.SourceFile,
			Names:      names,
		}
		rf.Content = renderRuleFile(rf, fmt.Sprintf("processes managed by unfairD profile %q", prof.Name))
		files = append(files, rf)
	}

	slices.SortFunc(files, func(a, b RuleFile) int {
		return strings.Compare(a.Filename, b.Filename)
	})
	return files
}

// Sync reconciles managed 99-unfaird-*.rules files in rulesDir against cfg.
// Only files containing ManagedMarker are overwritten or pruned; hand-written files are never removed.
func Sync(cfg *config.GlobalConfig, opts SyncOptions) (SyncResult, error) {
	if cfg == nil {
		return SyncResult{}, errors.New("ananicy: config is required")
	}
	dir := strings.TrimSpace(opts.RulesDir)
	if dir == "" {
		dir = cfg.Ananicy.RulesDir
	}
	if dir == "" {
		dir = config.DefaultAnanicyRulesDir
	}

	planned := Plan(cfg)
	res := SyncResult{
		RulesDir: dir,
		DryRun:   opts.DryRun,
		Planned:  planned,
	}

	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			res.DirAbsent = true
			if opts.QuietIfAbsent || opts.DryRun {
				res.ReloadSkipped = "rules directory does not exist"
				return res, nil
			}
			return res, fmt.Errorf("ananicy: rules directory %s does not exist (is ananicy-cpp installed?)", dir)
		}
		return res, fmt.Errorf("ananicy: stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return res, fmt.Errorf("ananicy: %s is not a directory", dir)
	}

	desiredByName := make(map[string]RuleFile, len(planned))
	for _, rf := range planned {
		desiredByName[rf.Filename] = rf
	}

	// 1. Create or update desired files only when content differs.
	for _, rf := range planned {
		fullPath := filepath.Join(dir, rf.Filename)
		existing, err := os.ReadFile(fullPath)
		switch {
		case err == nil:
			if string(existing) == rf.Content {
				res.Unchanged = append(res.Unchanged, rf.Filename)
				continue
			}
			if !opts.DryRun {
				if err := writeAtomic(fullPath, []byte(rf.Content)); err != nil {
					return res, err
				}
			}
			res.Updated = append(res.Updated, rf.Filename)

		case os.IsNotExist(err):
			if !opts.DryRun {
				if err := writeAtomic(fullPath, []byte(rf.Content)); err != nil {
					return res, err
				}
			}
			res.Created = append(res.Created, rf.Filename)

		default:
			return res, fmt.Errorf("ananicy: read %s: %w", fullPath, err)
		}
	}

	// 2. Remove stale unfairD-managed files whose profiles were removed or disabled.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return res, fmt.Errorf("ananicy: read dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !isManagedFilename(name) {
			continue
		}
		if _, keep := desiredByName[name]; keep {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if !hasManagedMarker(fullPath) {
			// Safety guard: never remove user-authored files lacking ManagedMarker.
			continue
		}
		if !opts.DryRun {
			if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
				return res, fmt.Errorf("ananicy: remove stale %s: %w", fullPath, err)
			}
		}
		res.Removed = append(res.Removed, name)
	}
	slices.Sort(res.Removed)

	// 3. Reload ananicy-cpp if anything actually changed.
	maybeReload(&res, cfg.Ananicy.ReloadBin, opts)
	return res, nil
}

// Clean removes all unfairD-managed 99-unfaird-*.rules files from rulesDir (leaving user files untouched)
// and reloads ananicy-cpp if any files were removed.
func Clean(rulesDir, reloadBin string, opts SyncOptions) (SyncResult, error) {
	dir := strings.TrimSpace(rulesDir)
	if dir == "" {
		dir = config.DefaultAnanicyRulesDir
	}
	if strings.TrimSpace(reloadBin) == "" {
		reloadBin = config.DefaultAnanicyBin
	}
	res := SyncResult{
		RulesDir: dir,
		DryRun:   opts.DryRun,
	}

	info, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			res.DirAbsent = true
			if opts.QuietIfAbsent || opts.DryRun {
				res.ReloadSkipped = "rules directory does not exist"
				return res, nil
			}
			return res, fmt.Errorf("ananicy: rules directory %s does not exist", dir)
		}
		return res, fmt.Errorf("ananicy: stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return res, fmt.Errorf("ananicy: %s is not a directory", dir)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return res, fmt.Errorf("ananicy: read dir %s: %w", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !isManagedFilename(name) {
			continue
		}
		fullPath := filepath.Join(dir, name)
		if !hasManagedMarker(fullPath) {
			continue
		}
		if !opts.DryRun {
			if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
				return res, fmt.Errorf("ananicy: remove %s: %w", fullPath, err)
			}
		}
		res.Removed = append(res.Removed, name)
	}
	slices.Sort(res.Removed)

	maybeReload(&res, reloadBin, opts)
	return res, nil
}

// ExtractCommNames extracts finite literal process names from a comm_regex pattern
// (e.g. "^osu!$" -> ["osu!"], "^(sing-box|xray)$" -> ["sing-box", "xray"],
// "^osu!(\\.exe)?$" -> ["osu!", "osu!.exe"]).
// Returns nil for empty or unbounded wildcard patterns (such as ".*") so broken regexes
// are never written into ananicy-cpp's literal "name" field.
func ExtractCommNames(commRegex string) []string {
	commRegex = strings.TrimSpace(commRegex)
	if commRegex == "" {
		return nil
	}
	re, err := syntax.Parse(commRegex, syntax.Perl)
	if err != nil {
		return nil
	}
	expanded, ok := expandRegexp(re.Simplify(), maxRegexExpansions)
	if !ok {
		return nil
	}
	return dedupSort(expanded)
}

func expandRegexp(re *syntax.Regexp, limit int) ([]string, bool) {
	if re == nil {
		return nil, false
	}
	switch re.Op {
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText:
		return []string{""}, true

	case syntax.OpLiteral:
		return []string{string(re.Rune)}, true

	case syntax.OpCapture:
		if len(re.Sub) != 1 {
			return nil, false
		}
		return expandRegexp(re.Sub[0], limit)

	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			part, ok := expandRegexp(sub, limit)
			if !ok {
				return nil, false
			}
			out = append(out, part...)
			if len(out) > limit {
				return nil, false
			}
		}
		return out, true

	case syntax.OpQuest:
		if len(re.Sub) != 1 {
			return nil, false
		}
		part, ok := expandRegexp(re.Sub[0], limit)
		if !ok || len(part)+1 > limit {
			return nil, false
		}
		return append([]string{""}, part...), true

	case syntax.OpConcat:
		acc := []string{""}
		for _, sub := range re.Sub {
			part, ok := expandRegexp(sub, limit)
			if !ok {
				return nil, false
			}
			next := make([]string, 0, len(acc)*len(part))
			for _, a := range acc {
				for _, b := range part {
					next = append(next, a+b)
					if len(next) > limit {
						return nil, false
					}
				}
			}
			acc = next
		}
		return acc, true

	default:
		// Unbounded quantifiers (OpStar/OpPlus), wildcards (OpAnyChar), char classes, etc.
		return nil, false
	}
}

func renderRuleFile(rf RuleFile, desc string) string {
	var b strings.Builder
	b.WriteString("# Auto-generated by unfairD — DO NOT EDIT MANUALLY\n")
	b.WriteString(ManagedMarker + "\n")
	fmt.Fprintf(&b, "# unfaird-source: %s\n", rf.SourceID)
	if rf.SourceFile != "" {
		fmt.Fprintf(&b, "# unfaird-origin: %s\n", rf.SourceFile)
	}
	fmt.Fprintf(&b, "# Neutralizes ananicy-cpp rules for %s.\n", desc)
	for _, name := range rf.Names {
		encoded, _ := json.Marshal(name)
		fmt.Fprintf(&b, "{ \"name\": %s }\n", encoded)
	}
	return b.String()
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+FilePrefix+"*.tmp")
	if err != nil {
		return fmt.Errorf("ananicy: create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("ananicy: write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("ananicy: chmod %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("ananicy: close %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("ananicy: rename %s -> %s: %w", tmpPath, path, err)
	}
	cleanup = false
	return nil
}

func isManagedFilename(name string) bool {
	return strings.HasPrefix(name, FilePrefix) && strings.HasSuffix(name, FileSuffix)
}

func hasManagedMarker(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Contains(data, []byte(ManagedMarker))
}

func maybeReload(res *SyncResult, reloadBin string, opts SyncOptions) {
	if opts.DryRun {
		res.ReloadSkipped = "dry-run"
		return
	}
	if opts.NoReload {
		res.ReloadSkipped = "disabled by --no-reload"
		return
	}
	if !res.Changed() {
		res.ReloadSkipped = "no files changed"
		return
	}

	if opts.ReloadFn != nil {
		if err := opts.ReloadFn(); err != nil {
			res.ReloadSkipped = fmt.Sprintf("reload failed (non-fatal): %v", err)
			return
		}
		res.Reloaded = true
		return
	}

	bin := strings.TrimSpace(reloadBin)
	if bin == "" || strings.EqualFold(bin, "none") {
		res.ReloadSkipped = "reload_bin disabled"
		return
	}
	resolved, err := exec.LookPath(bin)
	if err != nil {
		res.ReloadSkipped = fmt.Sprintf("%s not found in PATH", bin)
		return
	}
	out, err := exec.Command(resolved, "--reload").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			res.ReloadSkipped = fmt.Sprintf("%s --reload did not apply (%v: %s)", bin, err, msg)
		} else {
			res.ReloadSkipped = fmt.Sprintf("%s --reload did not apply (%v)", bin, err)
		}
		return
	}
	res.Reloaded = true
}

func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "profile"
	}
	return out
}

func uniqueFilename(slug string, used map[string]struct{}) string {
	base := FilePrefix + slug + FileSuffix
	if _, exists := used[base]; !exists {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s%s-%d%s", FilePrefix, slug, i, FileSuffix)
		if _, exists := used[cand]; !exists {
			return cand
		}
	}
}

func dedupSort(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}
