package ipc

import (
	"encoding/json"

	"github.com/totallynotzahar/unfairD/internal/config"
)

// Action names supported over the local Unix control socket.
const (
	ActionStatus   = "status"
	ActionInspect  = "inspect"
	ActionReload   = "reload"
	ActionOverride = "override"
	ActionPause    = "pause"
	ActionResume   = "resume"
)

// Request is a single newline-delimited JSON RPC message from CLI to daemon.
type Request struct {
	Action         string         `json:"action"`
	PID            int            `json:"pid,omitempty"`
	IncludeThreads bool           `json:"include_threads,omitempty"`
	ConfigPath     string         `json:"config_path,omitempty"`
	Target         string         `json:"target,omitempty"`
	Policy         *config.Policy `json:"policy,omitempty"`
	Clear          bool           `json:"clear,omitempty"`
}

// Response is a single newline-delimited JSON RPC reply from daemon to CLI.
type Response struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// ReloadResult summarizes a live configuration reload.
type ReloadResult struct {
	ConfigPath     string                 `json:"config_path"`
	ProfilesLoaded int                    `json:"profiles_loaded"`
	Warnings       []config.ConfigWarning `json:"warnings,omitempty"`
}

// OverrideResult confirms setting or clearing a manual policy override.
type OverrideResult struct {
	Target   string                 `json:"target"`
	Cleared  bool                   `json:"cleared"`
	Policy   *config.Policy         `json:"policy,omitempty"`
	Warnings []config.ConfigWarning `json:"warnings,omitempty"`
}
