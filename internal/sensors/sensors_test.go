package sensors

import (
	"encoding/binary"
	"testing"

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
