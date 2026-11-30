package config

import (
	"os"
	"path/filepath"
	"strings"
)

// ProcessIdentity carries the immutable /proc attributes used to match a process.
type ProcessIdentity struct {
	PID     int
	Comm    string
	Exe     string
	Cmdline string
}

// IsSelfProcess returns true if proc is the unfaird daemon itself (by PID or binary name).
// This guard is hardcoded in the engine so unfaird never alters its own scheduling policy.
func IsSelfProcess(proc ProcessIdentity, selfPID int) bool {
	if selfPID > 0 && proc.PID == selfPID {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(proc.Comm), "unfaird") {
		return true
	}
	if proc.Exe != "" {
		base := strings.TrimSuffix(filepath.Base(proc.Exe), " (deleted)")
		if strings.EqualFold(base, "unfaird") {
			return true
		}
	}
	return false
}

// Matches evaluates all specified match fields with logical AND semantics:
// every specified positive regex must match and exclude_cmdline_regex must not match.
func (m *MatchSpec) Matches(proc ProcessIdentity) bool {
	if m.commRe == nil && m.exeRe == nil && m.cmdlineRe == nil {
		return false
	}
	if m.commRe != nil && !m.commRe.MatchString(proc.Comm) {
		return false
	}
	if m.exeRe != nil && !m.exeRe.MatchString(proc.Exe) {
		return false
	}
	if m.cmdlineRe != nil && !m.cmdlineRe.MatchString(proc.Cmdline) {
		return false
	}
	if m.excludeRe != nil && m.excludeRe.MatchString(proc.Cmdline) {
		return false
	}
	return true
}

// MatchProcess returns the highest-priority enabled Profile matching proc, or nil.
// Hardcoded self-exclusion is always checked first using os.Getpid().
func (c *GlobalConfig) MatchProcess(proc ProcessIdentity) *Profile {
	return c.MatchProcessWithSelfPID(proc, os.Getpid())
}

// MatchProcessWithSelfPID allows injecting selfPID in tests.
func (c *GlobalConfig) MatchProcessWithSelfPID(proc ProcessIdentity, selfPID int) *Profile {
	if IsSelfProcess(proc, selfPID) {
		return nil
	}
	for _, p := range c.Profiles {
		if !p.IsEnabled() {
			continue
		}
		if p.Match.Matches(proc) {
			return p
		}
	}
	return nil
}
