package ipc

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

type stubHandler struct {
	reloadCount  int
	lastOverride string
	lastCleared  bool
	lastPolicy   *config.Policy
	paused       bool
}

func (h *stubHandler) Status(_ context.Context) (dispatcher.DaemonStatus, error) {
	return dispatcher.DaemonStatus{
		PowerProfile:    "performance",
		CompositorStack: "wayland",
		Compositor: compositor.State{
			Enabled:        true,
			Boosted:        true,
			Stack:          compositor.StackWayland,
			CurrentMaxRT:   2,
			CompositorPrio: 7,
			XWaylandPrio:   5,
		},
		ActiveTags:  []string{"game", "streaming"},
		ResyncCount: 3,
	}, nil
}

func (h *stubHandler) Inspect(_ context.Context, pid int) (dispatcher.InspectResult, error) {
	return dispatcher.InspectResult{
		PID:         pid,
		Identity:    config.ProcessIdentity{PID: pid, Comm: "osu!"},
		Matched:     true,
		ProfileName: "osu",
		Managed:     true,
		Contract: &config.Contract{
			ProfileName: "osu",
			Scheduler:   config.SchedFIFO,
			Priority:    1,
			Affinity:    topology.RolePCoresPhys,
		},
	}, nil
}

func (h *stubHandler) Reload(_ context.Context, configPath string) (ReloadResult, error) {
	h.reloadCount++
	if configPath == "" {
		configPath = "/etc/unfaird/config.hjson"
	}
	return ReloadResult{ConfigPath: configPath, ProfilesLoaded: 5}, nil
}

func (h *stubHandler) Override(_ context.Context, target string, pol *config.Policy, clear bool) (OverrideResult, error) {
	h.lastOverride = target
	h.lastCleared = clear
	h.lastPolicy = pol
	return OverrideResult{Target: target, Cleared: clear, Policy: pol}, nil
}

func (h *stubHandler) Pause(_ context.Context) (dispatcher.PauseResult, error) {
	already := h.paused
	h.paused = true
	return dispatcher.PauseResult{
		Paused:            true,
		AlreadyInState:    already,
		RevertedProcesses: 2,
	}, nil
}

func (h *stubHandler) Resume(_ context.Context) (dispatcher.PauseResult, error) {
	already := !h.paused
	h.paused = false
	return dispatcher.PauseResult{
		Paused:            false,
		AlreadyInState:    already,
		ManagedProcesses:  2,
		CompositorBoosted: true,
	}, nil
}

func TestServer_StaleSocketCleanup_Permissions_RPCs_AndExitRemoval(t *testing.T) {
	sockPath := filepath.Join(t.TempDir(), "control.sock")

	// 1. Create a stale Unix socket file (listen then close without removing file).
	staleLn, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("create stale socket: %v", err)
	}
	// Detach file removal behavior by creating a raw unix socket listener whose unlink we simulate,
	// or simply re-create a dead socket via UnixListener.SetUnlinkOnClose(false).
	staleLn.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = staleLn.Close()

	if _, err := os.Lstat(sockPath); err != nil {
		t.Fatalf("expected stale socket to exist before server start: %v", err)
	}

	handler := &stubHandler{}
	srv, err := NewServer(sockPath, handler, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ctx)
	}()

	// Wait until socket is listening and verify permissions are 0660.
	client := NewClient(sockPath)
	var st dispatcher.DaemonStatus
	deadline := time.Now().Add(2 * time.Second)
	for {
		st, err = client.Status(ctx)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("client.Status failed to connect: %v", err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	fi, err := os.Lstat(sockPath)
	if err != nil {
		t.Fatalf("lstat active socket: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o660 {
		t.Fatalf("socket permissions = %04o, want 0660", perm)
	}

	// Verify another Server refuses to overwrite an actively listening socket.
	dupSrv, _ := NewServer(sockPath, handler, nil)
	if err := dupSrv.Serve(ctx); err == nil {
		t.Fatalf("expected duplicate server on active socket to fail")
	}

	// Verify RPC responses.
	if st.PowerProfile != "performance" || st.Compositor.CompositorPrio != 7 {
		t.Fatalf("unexpected status: %+v", st)
	}

	insp, err := client.Inspect(ctx, 500)
	if err != nil || !insp.Matched || insp.ProfileName != "osu" {
		t.Fatalf("Inspect(500) = (%+v, %v)", insp, err)
	}

	rel, err := client.Reload(ctx, "")
	if err != nil || rel.ProfilesLoaded != 5 || handler.reloadCount != 1 {
		t.Fatalf("Reload = (%+v, %v) count=%d", rel, err, handler.reloadCount)
	}

	niceVal := -10
	ov, err := client.Override(ctx, "osu", &config.Policy{Scheduler: config.SchedOther, Nice: &niceVal}, false)
	if err != nil || ov.Target != "osu" || ov.Cleared {
		t.Fatalf("Override = (%+v, %v)", ov, err)
	}

	pRes, err := client.Pause(ctx)
	if err != nil || !pRes.Paused || pRes.AlreadyInState || pRes.RevertedProcesses != 2 {
		t.Fatalf("Pause = (%+v, %v)", pRes, err)
	}
	rRes, err := client.Resume(ctx)
	if err != nil || rRes.Paused || rRes.AlreadyInState || rRes.ManagedProcesses != 2 || !rRes.CompositorBoosted {
		t.Fatalf("Resume = (%+v, %v)", rRes, err)
	}

	// 2. Graceful shutdown must remove the socket file cleanly.
	cancel()
	if err := <-serveErr; err != nil {
		t.Fatalf("Serve exit error: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected socket %s to be removed on graceful shutdown, err=%v", sockPath, err)
	}
}
