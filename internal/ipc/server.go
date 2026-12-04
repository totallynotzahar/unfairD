package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/dispatcher"
)

const (
	socketMode         os.FileMode = 0o660
	socketDirMode      os.FileMode = 0o750
	connReadTimeout                = 5 * time.Second
	connWriteTimeout               = 5 * time.Second
	maxRequestBytes                = 1 << 20 // 1 MiB safety cap
	staleProbeTimeout              = 250 * time.Millisecond
)

// Handler serves control plane RPC requests on behalf of the running daemon.
type Handler interface {
	Status(ctx context.Context) (dispatcher.DaemonStatus, error)
	Inspect(ctx context.Context, pid int) (dispatcher.InspectResult, error)
	Reload(ctx context.Context, configPath string) (ReloadResult, error)
	Override(ctx context.Context, target string, pol *config.Policy, clear bool) (OverrideResult, error)
	Pause(ctx context.Context) (dispatcher.PauseResult, error)
	Resume(ctx context.Context) (dispatcher.PauseResult, error)
}

// ThreadInspectHandler is an optional extension of Handler supporting per-thread inspection (`inspect --threads`).
type ThreadInspectHandler interface {
	InspectWithThreads(ctx context.Context, pid int, includeThreads bool) (dispatcher.InspectResult, error)
}

// Server listens on a Unix domain socket and dispatches JSON control requests.
type Server struct {
	socketPath string
	handler    Handler
	logger     *slog.Logger
}

// NewServer creates a Unix control socket server bound to socketPath.
func NewServer(socketPath string, handler Handler, logger *slog.Logger) (*Server, error) {
	if socketPath == "" {
		return nil, errors.New("ipc: socket path is required")
	}
	if handler == nil {
		return nil, errors.New("ipc: handler is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		socketPath: socketPath,
		handler:    handler,
		logger:     logger,
	}, nil
}

// Serve prepares the Unix socket (safely removing stale sockets from crashed runs),
// enforces mode 0660, accepts connections until ctx is cancelled, and removes the socket
// cleanly on exit.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := s.listen()
	if err != nil {
		return err
	}

	// Ensure socket file is removed cleanly on graceful exit.
	defer func() {
		_ = ln.Close()
		if err := os.Remove(s.socketPath); err != nil && !os.IsNotExist(err) {
			s.logger.Warn("ipc: failed to remove socket on exit", "path", s.socketPath, "error", err)
		}
	}()

	stopDone := make(chan struct{})
	defer close(stopDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
		case <-stopDone:
		}
	}()

	s.logger.Info("ipc: listening on control socket", "path", s.socketPath)

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				wg.Wait()
				return nil
			}
			s.logger.Warn("ipc: accept error", "error", err)
			continue
		}

		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			s.handleConn(ctx, c)
		}(conn)
	}
}

func (s *Server) listen() (net.Listener, error) {
	dir := filepath.Dir(s.socketPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, socketDirMode); err != nil {
			return nil, fmt.Errorf("ipc: create socket dir %s: %w", dir, err)
		}
	}

	if err := removeStaleSocket(s.socketPath); err != nil {
		return nil, err
	}

	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return nil, fmt.Errorf("ipc: listen unix %s: %w", s.socketPath, err)
	}

	if err := os.Chmod(s.socketPath, socketMode); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.socketPath)
		return nil, fmt.Errorf("ipc: chmod 0660 %s: %w", s.socketPath, err)
	}

	return ln, nil
}

// removeStaleSocket checks whether socketPath already exists.
// If it is a dead Unix socket left behind by an unclean crash, it is safely removed.
// If another live daemon is actively listening on it (or it is not a socket), an error is returned.
func removeStaleSocket(socketPath string) error {
	fi, err := os.Lstat(socketPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("ipc: stat %s: %w", socketPath, err)
	}

	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("ipc: %s exists and is not a unix socket", socketPath)
	}

	probe, dialErr := net.DialTimeout("unix", socketPath, staleProbeTimeout)
	if dialErr == nil {
		_ = probe.Close()
		return fmt.Errorf("ipc: socket %s is already active (another unfaird daemon is running)", socketPath)
	}

	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("ipc: remove stale socket %s: %w", socketPath, err)
	}
	return nil
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(connReadTimeout))
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 4096), maxRequestBytes)

	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			s.writeResponse(conn, errorResponse(fmt.Errorf("read request: %w", err)))
		}
		return
	}

	var req Request
	if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
		s.writeResponse(conn, errorResponse(fmt.Errorf("decode request: %w", err)))
		return
	}

	resp := s.dispatch(ctx, req)
	s.writeResponse(conn, resp)
}

func (s *Server) dispatch(ctx context.Context, req Request) Response {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	switch req.Action {
	case ActionStatus:
		st, err := s.handler.Status(reqCtx)
		if err != nil {
			return errorResponse(err)
		}
		return okResponse(st)

	case ActionInspect:
		if req.PID <= 0 {
			return errorResponse(errors.New("inspect requires a positive pid"))
		}
		var (
			res dispatcher.InspectResult
			err error
		)
		if req.IncludeThreads {
			if tih, ok := s.handler.(ThreadInspectHandler); ok {
				res, err = tih.InspectWithThreads(reqCtx, req.PID, true)
			} else {
				res, err = s.handler.Inspect(reqCtx, req.PID)
			}
		} else {
			res, err = s.handler.Inspect(reqCtx, req.PID)
		}
		if err != nil {
			return errorResponse(err)
		}
		return okResponse(res)

	case ActionReload:
		res, err := s.handler.Reload(reqCtx, req.ConfigPath)
		if err != nil {
			return errorResponse(err)
		}
		return okResponse(res)

	case ActionOverride:
		if req.Target == "" {
			return errorResponse(errors.New("override requires target (profile name or pid:<N>)"))
		}
		res, err := s.handler.Override(reqCtx, req.Target, req.Policy, req.Clear)
		if err != nil {
			return errorResponse(err)
		}
		return okResponse(res)

	case ActionPause:
		res, err := s.handler.Pause(reqCtx)
		if err != nil {
			return errorResponse(err)
		}
		return okResponse(res)

	case ActionResume:
		res, err := s.handler.Resume(reqCtx)
		if err != nil {
			return errorResponse(err)
		}
		return okResponse(res)

	default:
		return errorResponse(fmt.Errorf("unknown action %q", req.Action))
	}
}

func (s *Server) writeResponse(conn net.Conn, resp Response) {
	_ = conn.SetWriteDeadline(time.Now().Add(connWriteTimeout))
	payload, err := json.Marshal(resp)
	if err != nil {
		payload = []byte(`{"ok":false,"error":"internal marshal error"}`)
	}
	payload = append(payload, '\n')
	_, _ = conn.Write(payload)
}

func okResponse(data any) Response {
	raw, err := json.Marshal(data)
	if err != nil {
		return errorResponse(err)
	}
	return Response{OK: true, Data: raw}
}

func errorResponse(err error) Response {
	return Response{OK: false, Error: err.Error()}
}
