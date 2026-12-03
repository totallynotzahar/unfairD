package sensors

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	// PowerProfileUnknown is the safe fallback when power-profiles-daemon is unavailable.
	PowerProfileUnknown = "unknown"

	dbusDaemonInterface  = "org.freedesktop.DBus"
	dbusDaemonPath       = dbus.ObjectPath("/org/freedesktop/DBus")
	dbusNameOwnerChanged = "NameOwnerChanged"

	dbusPropsInterface = "org.freedesktop.DBus.Properties"
	dbusPropsChanged   = "PropertiesChanged"
)

var defaultDBusBackoffs = []time.Duration{
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

type powerDBusTarget struct {
	Service   string
	Path      dbus.ObjectPath
	Interface string
}

// Primary UPower interface first, legacy net.hadess interface second.
var powerDBusTargets = []powerDBusTarget{
	{
		Service:   "org.freedesktop.UPower.PowerProfiles",
		Path:      "/org/freedesktop/UPower/PowerProfiles",
		Interface: "org.freedesktop.UPower.PowerProfiles",
	},
	{
		Service:   "net.hadess.PowerProfiles",
		Path:      "/net/hadess/PowerProfiles",
		Interface: "net.hadess.PowerProfiles",
	},
}

// PowerSource exposes the current system power profile and streams profile transitions.
type PowerSource interface {
	CurrentProfile() string
	Run(ctx context.Context, out chan<- string) error
}

// powerDBusConn abstracts the minimal D-Bus client operations needed by DBusPowerSensor
// so late service appearance, restarts, and bus disconnects can be unit-tested cleanly.
type powerDBusConn interface {
	NameHasOwner(service string) (bool, error)
	GetActiveProfile(target powerDBusTarget) (string, error)
	AddMatchSignal(options ...dbus.MatchOption) error
	Signal(ch chan<- *dbus.Signal)
	RemoveSignal(ch chan<- *dbus.Signal)
	Close() error
}

type realPowerDBusConn struct {
	conn *dbus.Conn
}

func dialSystemPowerDBus() (powerDBusConn, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, err
	}
	return &realPowerDBusConn{conn: conn}, nil
}

func (c *realPowerDBusConn) NameHasOwner(service string) (bool, error) {
	var hasOwner bool
	err := c.conn.BusObject().Call(dbusDaemonInterface+".NameHasOwner", 0, service).Store(&hasOwner)
	return hasOwner, err
}

func (c *realPowerDBusConn) GetActiveProfile(target powerDBusTarget) (string, error) {
	obj := c.conn.Object(target.Service, target.Path)
	v, err := obj.GetProperty(target.Interface + ".ActiveProfile")
	if err != nil {
		return "", err
	}
	prof, ok := extractProfileString(v.Value())
	if !ok {
		return "", errors.New("empty or non-string ActiveProfile property")
	}
	return prof, nil
}

func (c *realPowerDBusConn) AddMatchSignal(options ...dbus.MatchOption) error {
	return c.conn.AddMatchSignal(options...)
}

func (c *realPowerDBusConn) Signal(ch chan<- *dbus.Signal) {
	c.conn.Signal(ch)
}

func (c *realPowerDBusConn) RemoveSignal(ch chan<- *dbus.Signal) {
	c.conn.RemoveSignal(ch)
}

func (c *realPowerDBusConn) Close() error {
	return c.conn.Close()
}

// DBusPowerSensor reads ActiveProfile synchronously on initialization (when already present)
// and tracks power-profiles-daemon lifecycle and ActiveProfile transitions purely via D-Bus
// signals (NameOwnerChanged + PropertiesChanged) with 0% idle polling.
type DBusPowerSensor struct {
	mu       sync.RWMutex
	logger   *slog.Logger
	dialFn   func() (powerDBusConn, error)
	backoffs []time.Duration

	conn    powerDBusConn
	target  *powerDBusTarget
	current string
}

// NewDBusPowerSensor connects to the system D-Bus, synchronously reads ActiveProfile
// from org.freedesktop.UPower.PowerProfiles (falling back to net.hadess.PowerProfiles)
// if an owner is already present, and keeps the bus connection ready so Run can catch
// late startup or restarts of power-profiles-daemon via NameOwnerChanged.
func NewDBusPowerSensor(logger *slog.Logger) *DBusPowerSensor {
	return newDBusPowerSensorWithDial(logger, dialSystemPowerDBus, defaultDBusBackoffs)
}

func newDBusPowerSensorWithDial(logger *slog.Logger, dialFn func() (powerDBusConn, error), backoffs []time.Duration) *DBusPowerSensor {
	if logger == nil {
		logger = slog.Default()
	}
	if dialFn == nil {
		dialFn = dialSystemPowerDBus
	}
	if len(backoffs) == 0 {
		backoffs = defaultDBusBackoffs
	}

	s := &DBusPowerSensor{
		logger:   logger,
		dialFn:   dialFn,
		backoffs: backoffs,
		current:  PowerProfileUnknown,
	}

	conn, err := dialFn()
	if err != nil {
		logger.Warn("power sensor: system D-Bus unavailable at startup, will retry in background",
			"profile", PowerProfileUnknown, "error", err)
		return s
	}

	s.conn = conn
	if t, prof, ok := probeActivePowerTarget(conn); ok {
		s.target = &t
		s.current = prof
		logger.Info("power sensor: initialized via D-Bus",
			"service", t.Service, "profile", prof)
		return s
	}

	logger.Info("power sensor: connected to system D-Bus, waiting for power-profiles-daemon",
		"profile", PowerProfileUnknown)
	return s
}

// Close closes any active system D-Bus connection owned by the sensor.
// Useful for one-shot callers such as `unfaird dry-run` that never call Run.
func (s *DBusPowerSensor) Close() error {
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.mu.Unlock()
	if conn != nil {
		return conn.Close()
	}
	return nil
}

// CurrentProfile returns the most recently observed power profile.
func (s *DBusPowerSensor) CurrentProfile() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

// Run subscribes to NameOwnerChanged and PropertiesChanged signals for power-profiles-daemon
// and streams profile transitions on out until ctx is cancelled.
// If the system D-Bus is temporarily unavailable or disconnects, Run reconnects with bounded
// backoff and resumes event-driven signal handling.
func (s *DBusPowerSensor) Run(ctx context.Context, out chan<- string) error {
	attempt := 0

	for {
		if ctx.Err() != nil {
			_ = s.Close()
			return nil
		}

		conn, err := s.acquireConn()
		if err != nil {
			delay := s.backoffDelay(attempt)
			attempt++
			s.logger.Warn("power sensor: failed to connect to system D-Bus, retrying",
				"retry_in", delay.String(), "error", err)
			if !sleepWithContext(ctx, delay) {
				return nil
			}
			continue
		}

		if err := subscribePowerSignals(conn); err != nil {
			delay := s.backoffDelay(attempt)
			attempt++
			s.logger.Warn("power sensor: failed to subscribe to D-Bus signals, reconnecting",
				"retry_in", delay.String(), "error", err)
			s.releaseConn(conn)
			if !sleepWithContext(ctx, delay) {
				return nil
			}
			continue
		}

		sigCh := make(chan *dbus.Signal, 64)
		conn.Signal(sigCh)

		// Close any race window between initial dial/NewDBusPowerSensor and AddMatchSignal.
		s.reconcileActiveTarget(ctx, conn, out, "sync")

		// Connection and subscriptions are healthy; reset reconnect backoff.
		attempt = 0

		disconnected := s.watchSignals(ctx, conn, sigCh, out)
		conn.RemoveSignal(sigCh)
		s.releaseConn(conn)

		if !disconnected || ctx.Err() != nil {
			return nil
		}

		s.setTarget(nil)
		delay := s.backoffDelay(attempt)
		attempt++
		s.logger.Warn("power sensor: system D-Bus connection closed, reconnecting",
			"retry_in", delay.String())
		if !sleepWithContext(ctx, delay) {
			return nil
		}
	}
}

func (s *DBusPowerSensor) acquireConn() (powerDBusConn, error) {
	s.mu.Lock()
	if s.conn != nil {
		conn := s.conn
		s.mu.Unlock()
		return conn, nil
	}
	s.mu.Unlock()

	conn, err := s.dialFn()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.conn = conn
	s.mu.Unlock()
	return conn, nil
}

func (s *DBusPowerSensor) releaseConn(conn powerDBusConn) {
	if conn == nil {
		return
	}
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
	}
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *DBusPowerSensor) backoffDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(s.backoffs) {
		return s.backoffs[len(s.backoffs)-1]
	}
	return s.backoffs[attempt]
}

func (s *DBusPowerSensor) watchSignals(ctx context.Context, conn powerDBusConn, sigCh <-chan *dbus.Signal, out chan<- string) (disconnected bool) {
	for {
		select {
		case <-ctx.Done():
			return false
		case sig, ok := <-sigCh:
			if !ok {
				return true
			}
			s.handleSignal(ctx, conn, sig, out)
		}
	}
}

func (s *DBusPowerSensor) handleSignal(ctx context.Context, conn powerDBusConn, sig *dbus.Signal, out chan<- string) {
	if name, _, newOwner, ok := ParseNameOwnerChanged(sig); ok {
		if _, matched := matchPowerTargetByService(name); !matched {
			return
		}
		if newOwner != "" {
			s.reconcileActiveTarget(ctx, conn, out, "appeared")
			return
		}
		// Service lost its bus owner. Check whether another supported interface still has
		// an active owner (via NameHasOwner, never triggering D-Bus auto-start).
		if t, prof, found := probeActivePowerTarget(conn); found {
			s.setTarget(&t)
			if s.updateCurrent(prof) {
				emitProfile(ctx, out, prof)
			}
			return
		}
		prevTarget := s.currentTarget()
		s.setTarget(nil)
		if prevTarget != nil || s.CurrentProfile() != PowerProfileUnknown {
			s.logger.Warn("power sensor: power-profiles-daemon disappeared from D-Bus, waiting for service",
				"service", name, "profile", PowerProfileUnknown)
		}
		if s.updateCurrent(PowerProfileUnknown) {
			emitProfile(ctx, out, PowerProfileUnknown)
		}
		return
	}

	activeTarget := s.currentTarget()
	for i := range powerDBusTargets {
		t := powerDBusTargets[i]
		prof, changed := ParsePropertiesChanged(sig, t.Interface)
		if !changed {
			continue
		}
		if activeTarget == nil {
			cp := t
			s.setTarget(&cp)
			s.logger.Info("power sensor: power-profiles-daemon ready on D-Bus",
				"service", t.Service, "profile", prof)
		} else if activeTarget.Interface != t.Interface {
			// Ignore duplicate legacy PropertiesChanged when primary UPower interface is active.
			return
		}
		if s.updateCurrent(prof) {
			emitProfile(ctx, out, prof)
		}
		return
	}
}

func (s *DBusPowerSensor) reconcileActiveTarget(ctx context.Context, conn powerDBusConn, out chan<- string, reason string) {
	t, prof, ok := probeActivePowerTarget(conn)
	if !ok {
		if reason == "sync" {
			s.setTarget(nil)
			if s.updateCurrent(PowerProfileUnknown) {
				emitProfile(ctx, out, PowerProfileUnknown)
			}
		}
		return
	}
	prevTarget := s.currentTarget()
	cp := t
	s.setTarget(&cp)
	if prevTarget == nil || prevTarget.Service != t.Service {
		s.logger.Info("power sensor: power-profiles-daemon ready on D-Bus",
			"service", t.Service, "profile", prof, "trigger", reason)
	}
	if s.updateCurrent(prof) {
		emitProfile(ctx, out, prof)
	}
}

func subscribePowerSignals(conn powerDBusConn) error {
	for _, t := range powerDBusTargets {
		if err := conn.AddMatchSignal(
			dbus.WithMatchObjectPath(dbusDaemonPath),
			dbus.WithMatchInterface(dbusDaemonInterface),
			dbus.WithMatchMember(dbusNameOwnerChanged),
			dbus.WithMatchArg(0, t.Service),
		); err != nil {
			return err
		}
		if err := conn.AddMatchSignal(
			dbus.WithMatchObjectPath(t.Path),
			dbus.WithMatchInterface(dbusPropsInterface),
			dbus.WithMatchMember(dbusPropsChanged),
			dbus.WithMatchArg(0, t.Interface),
		); err != nil {
			return err
		}
	}
	return nil
}

// probeActivePowerTarget checks powerDBusTargets in priority order using NameHasOwner first
// so probing never triggers unintended D-Bus auto-activation during early boot or shutdown.
func probeActivePowerTarget(conn powerDBusConn) (powerDBusTarget, string, bool) {
	for i := range powerDBusTargets {
		t := powerDBusTargets[i]
		hasOwner, err := conn.NameHasOwner(t.Service)
		if err != nil || !hasOwner {
			continue
		}
		prof, err := conn.GetActiveProfile(t)
		if err != nil {
			continue
		}
		return t, prof, true
	}
	return powerDBusTarget{}, "", false
}

func matchPowerTargetByService(service string) (powerDBusTarget, bool) {
	for i := range powerDBusTargets {
		if powerDBusTargets[i].Service == service {
			return powerDBusTargets[i], true
		}
	}
	return powerDBusTarget{}, false
}

func (s *DBusPowerSensor) currentTarget() *powerDBusTarget {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.target == nil {
		return nil
	}
	cp := *s.target
	return &cp
}

func (s *DBusPowerSensor) setTarget(t *powerDBusTarget) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t == nil {
		s.target = nil
		return
	}
	cp := *t
	s.target = &cp
}

func (s *DBusPowerSensor) updateCurrent(prof string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == prof {
		return false
	}
	s.current = prof
	return true
}

func emitProfile(ctx context.Context, out chan<- string, prof string) {
	select {
	case out <- prof:
	case <-ctx.Done():
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ParseNameOwnerChanged extracts (name, oldOwner, newOwner) from an org.freedesktop.DBus.NameOwnerChanged signal.
// Exported for unit testing without requiring a live D-Bus daemon.
func ParseNameOwnerChanged(sig *dbus.Signal) (name, oldOwner, newOwner string, ok bool) {
	if sig == nil || len(sig.Body) < 3 {
		return "", "", "", false
	}
	if sig.Name != "" && sig.Name != dbusDaemonInterface+"."+dbusNameOwnerChanged {
		return "", "", "", false
	}
	name, ok1 := sig.Body[0].(string)
	oldOwner, ok2 := sig.Body[1].(string)
	newOwner, ok3 := sig.Body[2].(string)
	if !ok1 || !ok2 || !ok3 || strings.TrimSpace(name) == "" {
		return "", "", "", false
	}
	return name, oldOwner, newOwner, true
}

// ParsePropertiesChanged extracts ActiveProfile from a D-Bus PropertiesChanged signal.
// Exported for unit testing without requiring a live D-Bus daemon.
func ParsePropertiesChanged(sig *dbus.Signal, expectedIface string) (string, bool) {
	if sig == nil || len(sig.Body) < 2 {
		return "", false
	}
	if sig.Name != "" && sig.Name != dbusPropsInterface+"."+dbusPropsChanged {
		return "", false
	}
	iface, ok := sig.Body[0].(string)
	if !ok {
		return "", false
	}
	if expectedIface != "" && iface != expectedIface {
		return "", false
	}

	changedProps, ok := sig.Body[1].(map[string]dbus.Variant)
	if !ok {
		return "", false
	}
	raw, exists := changedProps["ActiveProfile"]
	if !exists {
		return "", false
	}
	return extractProfileString(raw.Value())
}

func extractProfileString(v any) (string, bool) {
	str, ok := v.(string)
	if !ok {
		return "", false
	}
	str = strings.TrimSpace(str)
	if str == "" {
		return "", false
	}
	return str, true
}
