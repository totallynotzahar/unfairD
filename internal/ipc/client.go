package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
)

// Client sends control RPCs to a running unfaird daemon over its Unix domain socket.
type Client struct {
	socketPath string
	timeout    time.Duration
}

// NewClient creates a Client targeting socketPath.
func NewClient(socketPath string) *Client {
	if socketPath == "" {
		socketPath = config.DefaultSocketPath
	}
	return &Client{
		socketPath: socketPath,
		timeout:    5 * time.Second,
	}
}

// Status queries the running daemon's runtime status.
func (c *Client) Status(ctx context.Context) (dispatcher.DaemonStatus, error) {
	var out dispatcher.DaemonStatus
	err := c.call(ctx, Request{Action: ActionStatus}, &out)
	return out, err
}

// Inspect queries how the running daemon classifies and schedules pid.
func (c *Client) Inspect(ctx context.Context, pid int) (dispatcher.InspectResult, error) {
	return c.InspectWithThreads(ctx, pid, false)
}

// InspectWithThreads queries how the running daemon classifies and schedules pid,
// optionally including live per-TID scheduling and matched thread rule rows.
func (c *Client) InspectWithThreads(ctx context.Context, pid int, includeThreads bool) (dispatcher.InspectResult, error) {
	var out dispatcher.InspectResult
	err := c.call(ctx, Request{Action: ActionInspect, PID: pid, IncludeThreads: includeThreads}, &out)
	return out, err
}

// Reload instructs the running daemon to reload configuration from disk.
func (c *Client) Reload(ctx context.Context, configPath string) (ReloadResult, error) {
	var out ReloadResult
	err := c.call(ctx, Request{Action: ActionReload, ConfigPath: configPath}, &out)
	return out, err
}

// Override sets or clears a manual policy override on the running daemon.
func (c *Client) Override(ctx context.Context, target string, pol *config.Policy, clear bool) (OverrideResult, error) {
	var out OverrideResult
	err := c.call(ctx, Request{
		Action: ActionOverride,
		Target: target,
		Policy: pol,
		Clear:  clear,
	}, &out)
	return out, err
}

// Pause instructs the running daemon to revert all managed tweaks and pause enforcement.
func (c *Client) Pause(ctx context.Context) (dispatcher.PauseResult, error) {
	var out dispatcher.PauseResult
	err := c.call(ctx, Request{Action: ActionPause}, &out)
	return out, err
}

// Resume instructs a paused daemon to rescan /proc and resume scheduling enforcement.
func (c *Client) Resume(ctx context.Context) (dispatcher.PauseResult, error) {
	var out dispatcher.PauseResult
	err := c.call(ctx, Request{Action: ActionResume}, &out)
	return out, err
}

func (c *Client) call(ctx context.Context, req Request, out any) error {
	var dialer net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	conn, err := dialer.DialContext(dialCtx, "unix", c.socketPath)
	if err != nil {
		return fmt.Errorf("connect to unfaird socket %s: %w", c.socketPath, err)
	}
	defer conn.Close()

	if dl, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(c.timeout))
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("encode request: %w", err)
	}
	payload = append(payload, '\n')
	if _, err := conn.Write(payload); err != nil {
		return fmt.Errorf("write request: %w", err)
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxRequestBytes)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return fmt.Errorf("read response: %w", err)
		}
		return errors.New("empty response from daemon")
	}

	var resp Response
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	if !resp.OK {
		return errors.New(resp.Error)
	}
	if out != nil && len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data, out); err != nil {
			return fmt.Errorf("decode response data: %w", err)
		}
	}
	return nil
}
