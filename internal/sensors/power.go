package sensors

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
)

const (
	// PowerProfileUnknown is the safe fallback when power-profiles-daemon is unavailable.
	PowerProfileUnknown = "unknown"

	dbusPropsInterface = "org.freedesktop.DBus.Properties"
	dbusPropsChanged   = "PropertiesChanged"
)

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

// DBusPowerSensor reads ActiveProfile synchronously on initialization and subsequently
// subscribes to PropertiesChanged signals on the Linux system D-Bus.
type DBusPowerSensor struct {
	mu      sync.RWMutex
	logger  *slog.Logger
	conn    *dbus.Conn
	target  *powerDBusTarget
	current string
}

// NewDBusPowerSensor connects to the system D-Bus, synchronously reads ActiveProfile
// from org.freedesktop.UPower.PowerProfiles (falling back to net.hadess.PowerProfiles),
// and gracefully falls back to PowerProfileUnknown if D-Bus or power-profiles-daemon is absent.
func NewDBusPowerSensor(logger *slog.Logger) *DBusPowerSensor {
	if logger == nil {
		logger = slog.Default()
	}
	s := &DBusPowerSensor{
		logger:  logger,
		current: PowerProfileUnknown,
	}

	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		logger.Warn("power sensor: system D-Bus unavailable, using fallback profile",
			"profile", PowerProfileUnknown, "error", err)
		return s
	}

	for i := range powerDBusTargets {
		t := powerDBusTargets[i]
		obj := conn.Object(t.Service, t.Path)
		v, err := obj.GetProperty(t.Interface + ".ActiveProfile")
		if err != nil {
			continue
		}
		if prof, ok := extractProfileString(v.Value()); ok {
			s.conn = conn
			s.target = &t
			s.current = prof
			logger.Info("power sensor: initialized via D-Bus",
				"service", t.Service, "profile", prof)
			return s
		}
	}

	_ = conn.Close()
	logger.Warn("power sensor: power-profiles-daemon not available on D-Bus, using fallback",
		"profile", PowerProfileUnknown)
	return s
}

// CurrentProfile returns the most recently observed power profile.
func (s *DBusPowerSensor) CurrentProfile() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current
}

// Run subscribes to PropertiesChanged signals (after the synchronous initial read)
// and emits changed profile names on out until ctx is cancelled.
func (s *DBusPowerSensor) Run(ctx context.Context, out chan<- string) error {
	if s.conn == nil || s.target == nil {
		<-ctx.Done()
		return nil
	}
	defer func() {
		_ = s.conn.Close()
	}()

	if err := s.conn.AddMatchSignal(
		dbus.WithMatchObjectPath(s.target.Path),
		dbus.WithMatchInterface(dbusPropsInterface),
		dbus.WithMatchMember(dbusPropsChanged),
		dbus.WithMatchArg(0, s.target.Interface),
	); err != nil {
		s.logger.Warn("power sensor: failed to subscribe to PropertiesChanged", "error", err)
		<-ctx.Done()
		return nil
	}

	sigCh := make(chan *dbus.Signal, 32)
	s.conn.Signal(sigCh)
	defer s.conn.RemoveSignal(sigCh)

	// Re-read once right after subscribing to close any tiny race window between
	// NewDBusPowerSensor's synchronous initial read and AddMatchSignal.
	if v, err := s.conn.Object(s.target.Service, s.target.Path).GetProperty(s.target.Interface + ".ActiveProfile"); err == nil {
		if prof, ok := extractProfileString(v.Value()); ok && s.updateCurrent(prof) {
			select {
			case out <- prof:
			case <-ctx.Done():
				return nil
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case sig, ok := <-sigCh:
			if !ok {
				return nil
			}
			prof, changed := ParsePropertiesChanged(sig, s.target.Interface)
			if !changed {
				continue
			}
			if s.updateCurrent(prof) {
				select {
				case out <- prof:
				case <-ctx.Done():
					return nil
				}
			}
		}
	}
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

// ParsePropertiesChanged extracts ActiveProfile from a D-Bus PropertiesChanged signal.
// Exported for unit testing without requiring a live D-Bus daemon.
func ParsePropertiesChanged(sig *dbus.Signal, expectedIface string) (string, bool) {
	if sig == nil || len(sig.Body) < 2 {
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
