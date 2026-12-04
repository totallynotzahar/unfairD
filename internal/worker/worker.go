package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/enforcer"
	"github.com/totallynotzahar/unfairD/internal/topology"
)

const (
	defaultDebounceMS = 100
	defaultResyncMS   = 1000
)

// ErrWorkerStopped is returned when UpdateContract targets a stopped worker.
var ErrWorkerStopped = errors.New("worker: stopped")

// Status is a thread-safe snapshot of a worker's latest state for CLI/IPC inspection.
type Status struct {
	PID             int                     `json:"pid"`
	Identity        config.ProcessIdentity  `json:"identity"`
	Contract        config.Contract         `json:"contract"`
	DisplayProtocol config.DisplayProtocol  `json:"display_protocol,omitempty"`
	ApplyCount      int64                   `json:"apply_count"`
	LastAppliedAt   time.Time               `json:"last_applied_at,omitempty"`
	LastResult      enforcer.ApplyResult    `json:"last_result"`
	LastErr         string                  `json:"last_err,omitempty"`
	Warnings        []config.ProcessWarning `json:"warnings,omitempty"`
}

type contractRequest struct {
	contract config.Contract
	ack      chan error
}

// Worker manages scheduling policy and affinity for a single matched PID in its own goroutine.
// It supports both "oneshot" and "rolling" modes, non-blocking FORK coalescing with debounce,
// periodic safety resync on /proc/<pid>/task/, and synchronous ack-barrier contract updates.
type Worker struct {
	pid      int
	identity config.ProcessIdentity
	enforcer *enforcer.Enforcer
	topo     *topology.Topology
	logger   *slog.Logger

	updateCh chan contractRequest
	forkCh   chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once

	mu            sync.RWMutex
	contract      config.Contract
	applyCount    int64
	lastAppliedAt time.Time
	lastResult    enforcer.ApplyResult
	lastErr       error
}

// New starts a per-PID worker goroutine. The caller should issue an initial
// UpdateContract call to enforce the first contract synchronously.
func New(
	identity config.ProcessIdentity,
	enf *enforcer.Enforcer,
	topo *topology.Topology,
	logger *slog.Logger,
) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	w := &Worker{
		pid:      identity.PID,
		identity: identity,
		enforcer: enf,
		topo:     topo,
		logger:   logger,
		updateCh: make(chan contractRequest),
		forkCh:   make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	go w.run()
	return w
}

// PID returns the process ID (TGID) managed by this worker.
func (w *Worker) PID() int {
	return w.pid
}

// NotifyFork signals a rolling worker that a thread was cloned inside its TGID.
// Strictly non-blocking so Netlink event reading never stalls.
func (w *Worker) NotifyFork() {
	select {
	case w.forkCh <- struct{}{}:
	default:
	}
}

// UpdateContract sends a new contract to the worker and blocks until the worker has
// applied it to all TIDs of the process and replied on its ack channel (synchronous barrier).
func (w *Worker) UpdateContract(ctx context.Context, c config.Contract) error {
	ack := make(chan error, 1)
	req := contractRequest{
		contract: c,
		ack:      ack,
	}

	select {
	case w.updateCh <- req:
	case <-w.doneCh:
		return ErrWorkerStopped
	case <-ctx.Done():
		return ctx.Err()
	}

	select {
	case err := <-ack:
		return err
	case <-w.doneCh:
		return ErrWorkerStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop terminates the worker goroutine and waits until it has fully exited,
// guaranteeing no further syscalls are issued for this PID after Stop returns.
func (w *Worker) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	<-w.doneCh
}

// Status returns a thread-safe snapshot of the worker's current contract and metrics.
func (w *Worker) Status() Status {
	w.mu.RLock()
	defer w.mu.RUnlock()

	st := Status{
		PID:           w.pid,
		Identity:      w.identity,
		Contract:      w.contract,
		ApplyCount:    w.applyCount,
		LastAppliedAt: w.lastAppliedAt,
		LastResult:    w.lastResult,
	}
	if w.lastErr != nil {
		st.LastErr = w.lastErr.Error()
	}
	return st
}

func (w *Worker) run() {
	defer close(w.doneCh)

	var (
		hasContract    bool
		current        config.Contract
		debounceTimer  *time.Timer
		debounceCh     <-chan time.Time
		debounceActive bool
		resyncTicker   *time.Ticker
		resyncCh       <-chan time.Time
		resyncInterval time.Duration
	)

	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() && debounceActive {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceActive = false
			debounceCh = nil
		}
	}

	reconfigureTimers := func(c config.Contract) {
		stopDebounce()
		if c.WorkerMode != config.WorkerRolling {
			if resyncTicker != nil {
				resyncTicker.Stop()
				resyncTicker = nil
				resyncCh = nil
				resyncInterval = 0
			}
			return
		}

		interval := resyncDuration(c)
		if resyncTicker == nil || interval != resyncInterval {
			if resyncTicker != nil {
				resyncTicker.Stop()
			}
			resyncTicker = time.NewTicker(interval)
			resyncCh = resyncTicker.C
			resyncInterval = interval
		}
	}

	defer func() {
		stopDebounce()
		if resyncTicker != nil {
			resyncTicker.Stop()
		}
	}()

	for {
		select {
		case <-w.stopCh:
			return

		case req := <-w.updateCh:
			current = req.contract
			hasContract = true
			err := w.apply(current)
			reconfigureTimers(current)
			req.ack <- err

		case <-w.forkCh:
			if !hasContract || current.WorkerMode != config.WorkerRolling {
				continue
			}
			if !debounceActive {
				d := debounceDuration(current)
				if debounceTimer == nil {
					debounceTimer = time.NewTimer(d)
				} else {
					debounceTimer.Reset(d)
				}
				debounceCh = debounceTimer.C
				debounceActive = true
			}

		case <-debounceCh:
			debounceActive = false
			debounceCh = nil
			if hasContract {
				_ = w.apply(current)
			}

		case <-resyncCh:
			if hasContract {
				_ = w.apply(current)
			}
		}
	}
}

func (w *Worker) apply(c config.Contract) error {
	var cpus []int
	if w.topo != nil && c.Affinity != "" {
		resolved, _, err := w.topo.Resolve(c.Affinity)
		if err != nil {
			w.recordApply(c, enforcer.ApplyResult{}, err)
			return err
		}
		cpus = resolved
	}

	target := enforcer.ApplyTarget{
		Scheduler:        c.Scheduler,
		Priority:         c.Priority,
		Nice:             c.Nice,
		CPUs:             cpus,
		AffinityRole:     c.Affinity,
		RespectProtected: true, // Per-profile protected_threads and thread_rules ALWAYS apply to regular workers.
		ProtectedThreads: c.ProtectedThreads,
		ThreadRules:      c.ThreadRules,
		Topo:             w.topo,
		RestoreNative:    c.RestoreNative,
	}

	res, err := w.enforcer.ApplyProcess(w.pid, target)
	w.recordApply(c, res, err)
	return err
}

func (w *Worker) recordApply(c config.Contract, res enforcer.ApplyResult, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.contract = c
	w.applyCount++
	w.lastAppliedAt = time.Now()
	w.lastResult = res
	w.lastErr = err
}

func debounceDuration(c config.Contract) time.Duration {
	ms := c.DebounceMS
	if ms <= 0 {
		ms = defaultDebounceMS
	}
	return time.Duration(ms) * time.Millisecond
}

func resyncDuration(c config.Contract) time.Duration {
	ms := c.ResyncMS
	if ms <= 0 {
		ms = defaultResyncMS
	}
	return time.Duration(ms) * time.Millisecond
}
