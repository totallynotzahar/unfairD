package procfs

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func buildDiagTestMsg(localIno uint32, peerIno uint32, sockName string) []byte {
	var attrs []byte
	if sockName != "" {
		// Attribute 0: UNIX_DIAG_NAME (intentionally odd length to test 4-byte alignment)
		nameBytes := []byte(sockName)
		nlaLen := nlaHdrLen + len(nameBytes)
		padded := nlaAlign(nlaLen)
		a := make([]byte, padded)
		binary.NativeEndian.PutUint16(a[0:2], uint16(nlaLen))
		binary.NativeEndian.PutUint16(a[2:4], 0) // UNIX_DIAG_NAME
		copy(a[4:], nameBytes)
		attrs = append(attrs, a...)
	}
	if peerIno != 0 {
		a := make([]byte, nlaHdrLen+4)
		binary.NativeEndian.PutUint16(a[0:2], uint16(nlaHdrLen+4))
		binary.NativeEndian.PutUint16(a[2:4], unixDiagPeer)
		binary.NativeEndian.PutUint32(a[4:8], peerIno)
		attrs = append(attrs, a...)
	}

	payload := make([]byte, unixDiagMsgLen+len(attrs))
	payload[0] = unix.AF_UNIX
	payload[1] = unix.SOCK_STREAM
	payload[2] = 1 // ESTABLISHED
	binary.NativeEndian.PutUint32(payload[4:8], localIno)
	copy(payload[unixDiagMsgLen:], attrs)

	msgLen := nlmsgHdrLen + len(payload)
	aligned := nlmsgAlign(msgLen)
	msg := make([]byte, aligned)
	binary.NativeEndian.PutUint32(msg[0:4], uint32(msgLen))
	binary.NativeEndian.PutUint16(msg[4:6], sockDiagByFamily)
	binary.NativeEndian.PutUint16(msg[6:8], unix.NLM_F_MULTI)
	binary.NativeEndian.PutUint32(msg[8:12], 1)
	copy(msg[nlmsgHdrLen:], payload)
	return msg
}

func buildNLMsgDone() []byte {
	msg := make([]byte, nlmsgHdrLen+4)
	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], unix.NLMSG_DONE)
	return msg
}

func buildNLMsgError(errno int32) []byte {
	msg := make([]byte, nlmsgHdrLen+4)
	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], unix.NLMSG_ERROR)
	binary.NativeEndian.PutUint32(msg[nlmsgHdrLen:nlmsgHdrLen+4], uint32(errno))
	return msg
}

func TestBuildAndParseUnixDiag(t *testing.T) {
	req := buildUnixDiagRequest(7)
	if len(req) != nlmsgHdrLen+unixDiagReqLen {
		t.Fatalf("request len = %d, want %d", len(req), nlmsgHdrLen+unixDiagReqLen)
	}
	if got := binary.NativeEndian.Uint16(req[4:6]); got != sockDiagByFamily {
		t.Fatalf("nlmsg_type = %d, want %d", got, sockDiagByFamily)
	}
	if got := binary.NativeEndian.Uint16(req[6:8]); got != (unix.NLM_F_REQUEST | unix.NLM_F_DUMP) {
		t.Fatalf("nlmsg_flags = 0x%x, want 0x%x", got, unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
	}
	if req[nlmsgHdrLen] != unix.AF_UNIX {
		t.Fatalf("sdiag_family = %d, want AF_UNIX", req[nlmsgHdrLen])
	}
	if got := binary.NativeEndian.Uint32(req[nlmsgHdrLen+12 : nlmsgHdrLen+16]); got != udiagShowPeer {
		t.Fatalf("udiag_show = 0x%x, want 0x%x", got, udiagShowPeer)
	}

	// Build a multi-message buffer: csgo client socket (1001 -> 2001), Xwayland server socket (2001 -> 1001),
	// a listening socket with no peer (3000 -> 0), then NLMSG_DONE.
	var stream []byte
	stream = append(stream, buildDiagTestMsg(1001, 2001, "")...)
	stream = append(stream, buildDiagTestMsg(2001, 1001, "@/tmp/.X11-unix/X0")...)
	stream = append(stream, buildDiagTestMsg(3000, 0, "/run/user/1000/wayland-0")...)
	stream = append(stream, buildNLMsgDone()...)

	peers := make(map[uint32]uint32)
	done, err := parseUnixDiagResponse(stream, peers)
	if err != nil {
		t.Fatalf("parseUnixDiagResponse: %v", err)
	}
	if !done {
		t.Fatal("expected done=true after NLMSG_DONE")
	}
	if peers[1001] != 2001 || peers[2001] != 1001 {
		t.Fatalf("unexpected peer map: %+v", peers)
	}
	if _, hasListen := peers[3000]; hasListen {
		t.Fatalf("listening socket without peer should not be inserted: %+v", peers)
	}

	// NLMSG_ERROR with -ENOENT must surface syscall.ENOENT.
	errStream := buildNLMsgError(-int32(syscall.ENOENT))
	if _, err := parseUnixDiagResponse(errStream, make(map[uint32]uint32)); !errors.Is(err, syscall.ENOENT) {
		t.Fatalf("expected ENOENT from NLMSG_ERROR, got %v", err)
	}
}

func TestIsXWaylandClient_MockProcAndPeers(t *testing.T) {
	root := t.TempDir()
	mkFD := func(pid int, fdName, target string) {
		t.Helper()
		dir := filepath.Join(root, itoa(pid), "fd")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		if err := os.Symlink(target, filepath.Join(dir, fdName)); err != nil {
			t.Fatalf("symlink %s -> %s: %v", fdName, target, err)
		}
	}

	// PID 200: Xwayland (holds server peer socket 20001 and listening socket 20000)
	mkFD(200, "0", "/dev/null")
	mkFD(200, "3", "socket:[20000]")
	mkFD(200, "14", "socket:[20001]")

	// PID 300: csgo_linux64 (XWayland client holding 10001 connected to 20001, plus PipeWire 10002)
	mkFD(300, "4", "socket:[10001]")
	mkFD(300, "5", "socket:[10002]")
	mkFD(300, "6", "pipe:[99999]")

	// PID 400: osu! (native Wayland client holding 30001 connected to kwin 40001)
	mkFD(400, "3", "socket:[30001]")

	reader := NewLinuxReaderAt(root)
	reader.UnixPeers = func() (map[uint32]uint32, error) {
		return map[uint32]uint32{
			10001: 20001, // csgo -> Xwayland
			20001: 10001, // Xwayland -> csgo
			10002: 50002, // csgo -> PipeWire
			30001: 40001, // osu! -> kwin_wayland
		}, nil
	}

	inodes, err := reader.ListSocketInodes(300)
	if err != nil {
		t.Fatalf("ListSocketInodes(300): %v", err)
	}
	if !slices.Equal(inodes, []uint32{10001, 10002}) {
		t.Fatalf("ListSocketInodes(300) = %v, want [10001 10002]", inodes)
	}

	// Positive XWayland match: csgo_linux64 -> true
	isXWay, err := reader.IsXWaylandClient(300, []int{200})
	if err != nil || !isXWay {
		t.Fatalf("IsXWaylandClient(csgo=300) = (%v, %v), want (true, nil)", isXWay, err)
	}

	// Negative native Wayland match: osu! -> false
	isXWay, err = reader.IsXWaylandClient(400, []int{200})
	if err != nil || isXWay {
		t.Fatalf("IsXWaylandClient(osu=400) = (%v, %v), want (false, nil)", isXWay, err)
	}

	// Missing Xwayland PID list -> false, nil
	isXWay, err = reader.IsXWaylandClient(300, nil)
	if err != nil || isXWay {
		t.Fatalf("IsXWaylandClient(no xwayland) = (%v, %v), want (false, nil)", isXWay, err)
	}

	// Vanished Xwayland PID -> false, nil (ENOENT ignored cleanly)
	isXWay, err = reader.IsXWaylandClient(300, []int{999999})
	if err != nil || isXWay {
		t.Fatalf("IsXWaylandClient(vanished xwayland) = (%v, %v), want (false, nil)", isXWay, err)
	}

	// Netlink dump error propagates cleanly
	wantErr := errors.New("netlink EPROTONOSUPPORT")
	reader.UnixPeers = func() (map[uint32]uint32, error) {
		return nil, wantErr
	}
	if _, err := reader.IsXWaylandClient(300, []int{200}); !errors.Is(err, wantErr) {
		t.Fatalf("expected netlink error propagation, got %v", err)
	}
}

func TestQueryUnixSocketPeers_LiveSocketpair(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("Socketpair: %v", err)
	}
	defer unix.Close(fds[0])
	defer unix.Close(fds[1])

	link0, err := os.Readlink(filepath.Join("/proc/self/fd", itoa(fds[0])))
	if err != nil {
		t.Fatalf("readlink fd0: %v", err)
	}
	link1, err := os.Readlink(filepath.Join("/proc/self/fd", itoa(fds[1])))
	if err != nil {
		t.Fatalf("readlink fd1: %v", err)
	}
	ino0, ok0 := parseSocketInode(link0)
	ino1, ok1 := parseSocketInode(link1)
	if !ok0 || !ok1 {
		t.Fatalf("parseSocketInode failed: %q (%v), %q (%v)", link0, ok0, link1, ok1)
	}

	peers, err := QueryUnixSocketPeers()
	if err != nil {
		t.Fatalf("QueryUnixSocketPeers (live kernel): %v", err)
	}
	if peers[ino0] != ino1 || peers[ino1] != ino0 {
		t.Fatalf("live NETLINK_SOCK_DIAG mismatch: ino0=%d->%d (want %d), ino1=%d->%d (want %d)",
			ino0, peers[ino0], ino1, ino1, peers[ino1], ino0)
	}
}

func itoa(n int) string {
	// Small helper avoiding extra imports in test helper.
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
