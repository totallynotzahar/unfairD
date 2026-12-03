package sensors

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"

	"github.com/totallynotzahar/unfairD/internal/compositor"
	"github.com/totallynotzahar/unfairD/internal/config"
	"github.com/totallynotzahar/unfairD/internal/procfs"
)

func buildTestNetlinkProcMsg(what uint32, body []byte) []byte {
	evLen := procEvHdrSz + len(body)
	totalLen := nlmsgHdrSize + cnMsgHdrSize + evLen
	alignedLen := nlmsgAlign(totalLen)
	buf := make([]byte, alignedLen)

	// nlmsghdr
	binary.NativeEndian.PutUint32(buf[0:4], uint32(totalLen))
	binary.NativeEndian.PutUint16(buf[4:6], unix.NLMSG_DONE)
	binary.NativeEndian.PutUint16(buf[6:8], 0)
	binary.NativeEndian.PutUint32(buf[8:12], 1)
	binary.NativeEndian.PutUint32(buf[12:16], 0)

	// cn_msg
	cn := buf[nlmsgHdrSize:]
	binary.NativeEndian.PutUint32(cn[0:4], CNIdxProc)
	binary.NativeEndian.PutUint32(cn[4:8], CNValProc)
	binary.NativeEndian.PutUint32(cn[8:12], 1)
	binary.NativeEndian.PutUint32(cn[12:16], 0)
	binary.NativeEndian.PutUint16(cn[16:18], uint16(evLen))
	binary.NativeEndian.PutUint16(cn[18:20], 0)

	// proc_event header
	ev := buf[nlmsgHdrSize+cnMsgHdrSize:]
	binary.NativeEndian.PutUint32(ev[0:4], what)
	binary.NativeEndian.PutUint32(ev[4:8], 2)       // cpu
	binary.NativeEndian.PutUint64(ev[8:16], 12345) // timestamp_ns
	copy(ev[procEvHdrSz:], body)
	return buf
}

func TestBuildMcastOpMessage(t *testing.T) {
	msg := BuildMcastOpMessage(4321, 7, ProcCNMcastListen)
	if len(msg) != nlmsgHdrSize+cnMsgHdrSize+4 {
		t.Fatalf("unexpected msg len %d", len(msg))
	}
	if got := binary.NativeEndian.Uint32(msg[0:4]); got != uint32(len(msg)) {
		t.Fatalf("nlmsg_len = %d, want %d", got, len(msg))
	}
	if got := binary.NativeEndian.Uint16(msg[4:6]); got != unix.NLMSG_DONE {
		t.Fatalf("nlmsg_type = %d, want NLMSG_DONE (%d)", got, unix.NLMSG_DONE)
	}
	if got := binary.NativeEndian.Uint32(msg[12:16]); got != 4321 {
		t.Fatalf("nlmsg_pid = %d, want 4321", got)
	}
	cn := msg[nlmsgHdrSize:]
	if binary.NativeEndian.Uint32(cn[0:4]) != CNIdxProc || binary.NativeEndian.Uint32(cn[4:8]) != CNValProc {
		t.Fatalf("unexpected cn_msg id")
	}
	if binary.NativeEndian.Uint32(msg[nlmsgHdrSize+cnMsgHdrSize:]) != ProcCNMcastListen {
		t.Fatalf("unexpected mcast op")
	}
}

func TestParseNetlinkPacket_ForkExecExitAndMultiMsg(t *testing.T) {
	// 1. FORK: thread clone inside osu! (parent_tgid=500, parent_tid=500, child_tid=512, child_tgid=500)
	forkBody := make([]byte, 16)
	binary.NativeEndian.PutUint32(forkBody[0:4], 500)  // parent_pid (TID)
	binary.NativeEndian.PutUint32(forkBody[4:8], 500)  // parent_tgid (PID)
	binary.NativeEndian.PutUint32(forkBody[8:12], 512) // child_pid (TID)
	binary.NativeEndian.PutUint32(forkBody[12:16], 500) // child_tgid (PID)

	// 2. EXEC: new process 700
	execBody := make([]byte, 8)
	binary.NativeEndian.PutUint32(execBody[0:4], 700)
	binary.NativeEndian.PutUint32(execBody[4:8], 700)

	// 3. EXIT of auxiliary thread (TID 512 != TGID 500) -> IsProcessExit() must be false!
	auxExitBody := make([]byte, 24)
	binary.NativeEndian.PutUint32(auxExitBody[0:4], 512) // process_pid (TID)
	binary.NativeEndian.PutUint32(auxExitBody[4:8], 500) // process_tgid (PID)
	binary.NativeEndian.PutUint32(auxExitBody[8:12], 0)  // exit_code

	// 4. EXIT of main thread (TID 500 == TGID 500) -> IsProcessExit() must be true!
	mainExitBody := make([]byte, 24)
	binary.NativeEndian.PutUint32(mainExitBody[0:4], 500)
	binary.NativeEndian.PutUint32(mainExitBody[4:8], 500)
	binary.NativeEndian.PutUint32(mainExitBody[8:12], 9)

	var combined []byte
	combined = append(combined, buildTestNetlinkProcMsg(ProcEventWhatFork, forkBody)...)
	combined = append(combined, buildTestNetlinkProcMsg(ProcEventWhatExec, execBody)...)
	combined = append(combined, buildTestNetlinkProcMsg(ProcEventWhatExit, auxExitBody)...)
	combined = append(combined, buildTestNetlinkProcMsg(ProcEventWhatExit, mainExitBody)...)

	events := ParseNetlinkPacket(combined)
	if len(events) != 4 {
		t.Fatalf("parsed %d events, want 4: %+v", len(events), events)
	}

	// Verify FORK mapping (pid=TID, tgid=PID).
	if events[0].Kind != ProcEventFork || events[0].PID != 500 || events[0].TID != 512 || events[0].ParentPID != 500 {
		t.Fatalf("unexpected FORK event: %+v", events[0])
	}

	// Verify EXEC mapping.
	if events[1].Kind != ProcEventExec || events[1].PID != 700 || events[1].TID != 700 {
		t.Fatalf("unexpected EXEC event: %+v", events[1])
	}

	// Verify auxiliary thread EXIT is NOT a whole-process exit.
	if events[2].Kind != ProcEventExit || events[2].PID != 500 || events[2].TID != 512 || events[2].IsProcessExit() {
		t.Fatalf("auxiliary thread exit misclassified: %+v", events[2])
	}

	// Verify main thread EXIT IS a whole-process exit.
	if events[3].Kind != ProcEventExit || events[3].PID != 500 || events[3].TID != 500 || !events[3].IsProcessExit() || events[3].ExitCode != 9 {
		t.Fatalf("main thread exit misclassified: %+v", events[3])
	}
}

func TestParsePropertiesChanged(t *testing.T) {
	sig := &dbus.Signal{
		Body: []any{
			"org.freedesktop.UPower.PowerProfiles",
			map[string]dbus.Variant{
				"ActiveProfile": dbus.MakeVariant("performance"),
			},
			[]string{},
		},
	}

	prof, ok := ParsePropertiesChanged(sig, "org.freedesktop.UPower.PowerProfiles")
	if !ok || prof != "performance" {
		t.Fatalf("ParsePropertiesChanged = (%q, %v), want (performance, true)", prof, ok)
	}

	// Wrong interface must be ignored.
	if _, ok := ParsePropertiesChanged(sig, "net.hadess.PowerProfiles"); ok {
		t.Fatalf("expected interface mismatch to be ignored")
	}

	// Unrelated property change must be ignored.
	otherSig := &dbus.Signal{
		Body: []any{
			"org.freedesktop.UPower.PowerProfiles",
			map[string]dbus.Variant{
				"PerformanceDegraded": dbus.MakeVariant("lap-detected"),
			},
		},
	}
	if _, ok := ParsePropertiesChanged(otherSig, "org.freedesktop.UPower.PowerProfiles"); ok {
		t.Fatalf("expected unrelated property change to be ignored")
	}
}

type stubProcReader struct {
	procs []config.ProcessIdentity
}

func (s stubProcReader) ReadProcess(pid int) (config.ProcessIdentity, error) {
	return config.ProcessIdentity{}, nil
}
func (s stubProcReader) ListProcesses() ([]config.ProcessIdentity, error) { return s.procs, nil }
func (s stubProcReader) ListThreads(pid int) ([]int, error)               { return nil, nil }
func (s stubProcReader) ReadThreadStat(pid, tid int) (procfs.ThreadStat, error) {
	return procfs.ThreadStat{}, nil
}
func (s stubProcReader) ListThreadStats(pid int) ([]procfs.ThreadStat, error) { return nil, nil }

func TestCompositorSensor_Detect(t *testing.T) {
	cs := NewCompositorSensor(stubProcReader{
		procs: []config.ProcessIdentity{
			{PID: 100, Comm: "kwin_wayland", Exe: "/usr/bin/kwin_wayland"},
			{PID: 101, Comm: "Xwayland", Exe: "/usr/bin/Xwayland"},
		},
	})
	if got := cs.CurrentStack(); got != compositor.StackWayland {
		t.Fatalf("CurrentStack = %q, want wayland", got)
	}
}

func TestParseNameOwnerChanged(t *testing.T) {
	sig := &dbus.Signal{
		Name: "org.freedesktop.DBus.NameOwnerChanged",
		Body: []any{"org.freedesktop.UPower.PowerProfiles", "", ":1.42"},
	}
	name, oldOwner, newOwner, ok := ParseNameOwnerChanged(sig)
	if !ok || name != "org.freedesktop.UPower.PowerProfiles" || oldOwner != "" || newOwner != ":1.42" {
		t.Fatalf("ParseNameOwnerChanged = (%q, %q, %q, %v), want (UPower, \"\", :1.42, true)", name, oldOwner, newOwner, ok)
	}

	// Wrong signal name must be ignored.
	wrong := &dbus.Signal{
		Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{"org.freedesktop.UPower.PowerProfiles", "", ":1.42"},
	}
	if _, _, _, ok := ParseNameOwnerChanged(wrong); ok {
		t.Fatalf("expected non-NameOwnerChanged signal to be ignored")
	}
}

type fakePowerDBusConn struct {
	mu          sync.Mutex
	owners      map[string]bool
	profiles    map[string]string
	matchCount  int
	closed      bool
	sigCh       chan<- *dbus.Signal
	subscribed  chan struct{}
	subOnce     sync.Once
	getAttempts int
}

func newFakePowerDBusConn() *fakePowerDBusConn {
	return &fakePowerDBusConn{
		owners:     make(map[string]bool),
		profiles:   make(map[string]string),
		subscribed: make(chan struct{}),
	}
}

func (f *fakePowerDBusConn) SetService(service string, owned bool, profile string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owners[service] = owned
	if owned {
		f.profiles[service] = profile
	} else {
		delete(f.profiles, service)
	}
}

func (f *fakePowerDBusConn) NameHasOwner(service string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false, errors.New("connection closed")
	}
	return f.owners[service], nil
}

func (f *fakePowerDBusConn) GetActiveProfile(target powerDBusTarget) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getAttempts++
	if f.closed {
		return "", errors.New("connection closed")
	}
	prof, ok := f.profiles[target.Service]
	if !ok {
		return "", errors.New("service unavailable")
	}
	return prof, nil
}

func (f *fakePowerDBusConn) AddMatchSignal(options ...dbus.MatchOption) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return errors.New("connection closed")
	}
	f.matchCount++
	return nil
}

func (f *fakePowerDBusConn) Signal(ch chan<- *dbus.Signal) {
	f.mu.Lock()
	f.sigCh = ch
	f.mu.Unlock()
	f.subOnce.Do(func() { close(f.subscribed) })
}

func (f *fakePowerDBusConn) RemoveSignal(ch chan<- *dbus.Signal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sigCh == ch {
		f.sigCh = nil
	}
}

func (f *fakePowerDBusConn) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakePowerDBusConn) Emit(sig *dbus.Signal) {
	f.mu.Lock()
	ch := f.sigCh
	f.mu.Unlock()
	if ch != nil {
		ch <- sig
	}
}

func (f *fakePowerDBusConn) SimulateBusDisconnect() {
	f.mu.Lock()
	ch := f.sigCh
	f.sigCh = nil
	f.closed = true
	f.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func waitProfile(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("received profile %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for profile %q", want)
	}
}

func TestDBusPowerSensor_LateAppearanceAndSwitch(t *testing.T) {
	fake := newFakePowerDBusConn()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	// At boot, power-profiles-daemon is not yet on the bus (no NameHasOwner).
	s := newDBusPowerSensorWithDial(quiet, func() (powerDBusConn, error) {
		return fake, nil
	}, []time.Duration{5 * time.Millisecond})

	if got := s.CurrentProfile(); got != PowerProfileUnknown {
		t.Fatalf("initial CurrentProfile = %q, want %q", got, PowerProfileUnknown)
	}
	// Ensure NameHasOwner gate prevented premature GetActiveProfile (no D-Bus auto-activation).
	fake.mu.Lock()
	attempts := fake.getAttempts
	fake.mu.Unlock()
	if attempts != 0 {
		t.Fatalf("GetActiveProfile called %d times while NameHasOwner=false, want 0", attempts)
	}

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan string, 16)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()

	<-fake.subscribed

	// power-profiles-daemon starts 13s later in graphical.target and acquires both bus names.
	fake.SetService("org.freedesktop.UPower.PowerProfiles", true, "performance")
	fake.SetService("net.hadess.PowerProfiles", true, "performance")
	fake.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.NameOwnerChanged",
		Body: []any{"org.freedesktop.UPower.PowerProfiles", "", ":1.42"},
	})
	fake.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.NameOwnerChanged",
		Body: []any{"net.hadess.PowerProfiles", "", ":1.42"},
	})

	waitProfile(t, out, "performance")
	if got := s.CurrentProfile(); got != "performance" {
		t.Fatalf("CurrentProfile after appearance = %q, want performance", got)
	}

	// User switches profile to balanced -> both UPower and legacy net.hadess emit PropertiesChanged.
	fake.SetService("org.freedesktop.UPower.PowerProfiles", true, "balanced")
	fake.SetService("net.hadess.PowerProfiles", true, "balanced")
	fake.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{
			"org.freedesktop.UPower.PowerProfiles",
			map[string]dbus.Variant{"ActiveProfile": dbus.MakeVariant("balanced")},
			[]string{},
		},
	})
	fake.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{
			"net.hadess.PowerProfiles",
			map[string]dbus.Variant{"ActiveProfile": dbus.MakeVariant("balanced")},
			[]string{},
		},
	})

	waitProfile(t, out, "balanced")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("unexpected duplicate profile events remaining: %d", len(out))
	}
}

func TestDBusPowerSensor_DisappearAndRestart(t *testing.T) {
	fake := newFakePowerDBusConn()
	fake.SetService("org.freedesktop.UPower.PowerProfiles", true, "performance")
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	s := newDBusPowerSensorWithDial(quiet, func() (powerDBusConn, error) {
		return fake, nil
	}, []time.Duration{5 * time.Millisecond})
	if got := s.CurrentProfile(); got != "performance" {
		t.Fatalf("initial CurrentProfile = %q, want performance", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan string, 16)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()

	<-fake.subscribed

	// power-profiles-daemon stops.
	fake.SetService("org.freedesktop.UPower.PowerProfiles", false, "")
	fake.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.NameOwnerChanged",
		Body: []any{"org.freedesktop.UPower.PowerProfiles", ":1.42", ""},
	})
	waitProfile(t, out, PowerProfileUnknown)

	// power-profiles-daemon restarts with power-saver.
	fake.SetService("org.freedesktop.UPower.PowerProfiles", true, "power-saver")
	fake.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.NameOwnerChanged",
		Body: []any{"org.freedesktop.UPower.PowerProfiles", "", ":1.99"},
	})
	waitProfile(t, out, "power-saver")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func TestDBusPowerSensor_StartupRaceClosedAfterSubscribe(t *testing.T) {
	fake := newFakePowerDBusConn()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	s := newDBusPowerSensorWithDial(quiet, func() (powerDBusConn, error) {
		return fake, nil
	}, []time.Duration{5 * time.Millisecond})
	if got := s.CurrentProfile(); got != PowerProfileUnknown {
		t.Fatalf("initial CurrentProfile = %q, want unknown", got)
	}

	// Service appears before Run subscribes (no NameOwnerChanged will be delivered for it).
	fake.SetService("org.freedesktop.UPower.PowerProfiles", true, "balanced")

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan string, 16)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()

	waitProfile(t, out, "balanced")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}

func TestDBusPowerSensor_ReconnectOnBusDisconnect(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))

	conn1 := newFakePowerDBusConn()
	conn1.SetService("org.freedesktop.UPower.PowerProfiles", true, "performance")

	conn2 := newFakePowerDBusConn()
	conn2.SetService("org.freedesktop.UPower.PowerProfiles", true, "balanced")

	var mu sync.Mutex
	dialCount := 0
	dialFn := func() (powerDBusConn, error) {
		mu.Lock()
		defer mu.Unlock()
		dialCount++
		switch dialCount {
		case 1:
			// Simulate system D-Bus unavailable at early boot.
			return nil, errors.New("dbus not ready")
		case 2:
			return conn1, nil
		default:
			return conn2, nil
		}
	}

	s := newDBusPowerSensorWithDial(quiet, dialFn, []time.Duration{5 * time.Millisecond})
	if got := s.CurrentProfile(); got != PowerProfileUnknown {
		t.Fatalf("initial CurrentProfile = %q, want unknown", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan string, 16)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, out) }()

	// Run retries dial, connects to conn1, and immediately picks up performance.
	waitProfile(t, out, "performance")

	// Simulate dbus-broker restart closing conn1.
	conn1.SimulateBusDisconnect()

	// Run reconnects to conn2 and picks up balanced.
	waitProfile(t, out, "balanced")

	// Live signals continue working on conn2.
	conn2.SetService("org.freedesktop.UPower.PowerProfiles", true, "power-saver")
	conn2.Emit(&dbus.Signal{
		Name: "org.freedesktop.DBus.Properties.PropertiesChanged",
		Body: []any{
			"org.freedesktop.UPower.PowerProfiles",
			map[string]dbus.Variant{"ActiveProfile": dbus.MakeVariant("power-saver")},
			[]string{},
		},
	})
	waitProfile(t, out, "power-saver")

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
}
