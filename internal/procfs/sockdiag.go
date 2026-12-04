package procfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Linux NETLINK_SOCK_DIAG / AF_UNIX diagnostic constants (<linux/sock_diag.h>, <linux/unix_diag.h>).
const (
	sockDiagByFamily uint16 = 20
	udiagShowPeer    uint32 = 1 << 2 // UDIAG_SHOW_PEER (0x04)
	unixDiagPeer     uint16 = 2      // UNIX_DIAG_PEER attribute carrying uint32 peer inode

	nlmsgHdrLen     = 16
	unixDiagReqLen  = 24
	unixDiagMsgLen  = 16
	nlaHdrLen       = 4
	nlaTypeMask     = 0x3fff
	sockDiagBufSize = 64 * 1024
)

// SocketInodeReader is an optional extension to Reader for listing open socket inodes
// from /proc/<pid>/fd.
type SocketInodeReader interface {
	ListSocketInodes(pid int) ([]uint32, error)
}

// UnixPeerDumper queries the kernel (via NETLINK_SOCK_DIAG) for AF_UNIX local_inode -> peer_inode pairs.
type UnixPeerDumper func() (map[uint32]uint32, error)

// XWaylandDetector is an optional extension to Reader that classifies whether targetPID
// holds an active AF_UNIX socket connected to any of the given Xwayland PIDs.
type XWaylandDetector interface {
	IsXWaylandClient(targetPID int, xwaylandPIDs []int) (bool, error)
}

// ListSocketInodes reads /proc/<pid>/fd and returns all unique socket:[<inode>] inodes sorted ascending.
// Transient ENOENT errors on individual descriptors closing mid-scan are ignored.
func (r *LinuxReader) ListSocketInodes(pid int) ([]uint32, error) {
	if pid <= 0 {
		return nil, nil
	}
	fdDir := filepath.Join(r.Root, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return nil, err
	}

	seen := make(map[uint32]struct{}, len(entries))
	inodes := make([]uint32, 0, len(entries))
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(fdDir, e.Name()))
		if err != nil {
			continue
		}
		ino, ok := parseSocketInode(target)
		if !ok {
			continue
		}
		if _, dup := seen[ino]; dup {
			continue
		}
		seen[ino] = struct{}{}
		inodes = append(inodes, ino)
	}
	slices.Sort(inodes)
	return inodes, nil
}

// IsXWaylandClient reports whether targetPID has at least one AF_UNIX socket whose kernel peer
// belongs to any of xwaylandPIDs. Works across Steam Linux Runtime (srt-bwrap) namespaces using
// /proc/<pid>/fd + pure-Go NETLINK_SOCK_DIAG (CGO_ENABLED=0, ~0.2 ms, zero external binaries).
func (r *LinuxReader) IsXWaylandClient(targetPID int, xwaylandPIDs []int) (bool, error) {
	if targetPID <= 0 || len(xwaylandPIDs) == 0 {
		return false, nil
	}

	targetInodes, err := r.ListSocketInodes(targetPID)
	if err != nil {
		if IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("procfs: list target %d sockets: %w", targetPID, err)
	}
	if len(targetInodes) == 0 {
		return false, nil
	}

	var xwayInodes []uint32
	var firstXWayErr error
	readableXWay := 0
	for _, xpid := range xwaylandPIDs {
		if xpid <= 0 {
			continue
		}
		inos, err := r.ListSocketInodes(xpid)
		if err != nil {
			if IsNotExist(err) {
				continue
			}
			if firstXWayErr == nil {
				firstXWayErr = fmt.Errorf("procfs: list Xwayland %d sockets: %w", xpid, err)
			}
			continue
		}
		readableXWay++
		xwayInodes = append(xwayInodes, inos...)
	}
	if readableXWay == 0 {
		if firstXWayErr != nil {
			return false, firstXWayErr
		}
		return false, nil
	}
	if len(xwayInodes) == 0 {
		return false, nil
	}

	dumper := r.UnixPeers
	if dumper == nil {
		dumper = QueryUnixSocketPeers
	}
	peers, err := dumper()
	if err != nil {
		return false, err
	}
	return MatchXWaylandPeers(targetInodes, xwayInodes, peers), nil
}

// MatchXWaylandPeers returns true if any socket inode in targetInodes is paired with
// any socket inode in xwayInodes via the AF_UNIX peer map.
func MatchXWaylandPeers(targetInodes, xwayInodes []uint32, peers map[uint32]uint32) bool {
	if len(targetInodes) == 0 || len(xwayInodes) == 0 || len(peers) == 0 {
		return false
	}
	xwaySet := make(map[uint32]struct{}, len(xwayInodes))
	for _, ino := range xwayInodes {
		xwaySet[ino] = struct{}{}
	}
	targetSet := make(map[uint32]struct{}, len(targetInodes))
	for _, ino := range targetInodes {
		targetSet[ino] = struct{}{}
		if peer, ok := peers[ino]; ok {
			if _, hit := xwaySet[peer]; hit {
				return true
			}
		}
	}
	for _, ino := range xwayInodes {
		if peer, ok := peers[ino]; ok {
			if _, hit := targetSet[peer]; hit {
				return true
			}
		}
	}
	return false
}

// QueryUnixSocketPeers executes a single pure-Go NETLINK_SOCK_DIAG dump for AF_UNIX sockets
// requesting UDIAG_SHOW_PEER and returns a map of local_inode -> peer_inode.
func QueryUnixSocketPeers() (map[uint32]uint32, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return nil, fmt.Errorf("procfs: open NETLINK_SOCK_DIAG socket: %w", err)
	}
	defer unix.Close(fd)

	// Guard against unexpected blocking with a bounded recv timeout.
	tv := unix.Timeval{Sec: 0, Usec: 500_000}
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv)

	sa := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	if err := unix.Bind(fd, sa); err != nil {
		return nil, fmt.Errorf("procfs: bind NETLINK_SOCK_DIAG socket: %w", err)
	}

	req := buildUnixDiagRequest(1)
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("procfs: send NETLINK_SOCK_DIAG request: %w", err)
	}

	peers := make(map[uint32]uint32, 256)
	buf := make([]byte, sockDiagBufSize)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, fmt.Errorf("procfs: recv NETLINK_SOCK_DIAG response: %w", err)
		}
		if n == 0 {
			break
		}
		done, err := parseUnixDiagResponse(buf[:n], peers)
		if err != nil {
			return nil, err
		}
		if done {
			break
		}
	}
	return peers, nil
}

// buildUnixDiagRequest constructs a Netlink SOCK_DIAG_BY_FAMILY dump request for AF_UNIX
// sockets with UDIAG_SHOW_PEER enabled.
func buildUnixDiagRequest(seq uint32) []byte {
	totalLen := nlmsgHdrLen + unixDiagReqLen
	buf := make([]byte, totalLen)

	// struct nlmsghdr (16 bytes)
	binary.NativeEndian.PutUint32(buf[0:4], uint32(totalLen))
	binary.NativeEndian.PutUint16(buf[4:6], sockDiagByFamily)
	binary.NativeEndian.PutUint16(buf[6:8], unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
	binary.NativeEndian.PutUint32(buf[8:12], seq)
	binary.NativeEndian.PutUint32(buf[12:16], 0)

	// struct unix_diag_req (24 bytes)
	p := buf[nlmsgHdrLen:]
	p[0] = unix.AF_UNIX // sdiag_family
	p[1] = 0            // sdiag_protocol
	// p[2:4] pad = 0
	binary.NativeEndian.PutUint32(p[4:8], ^uint32(0))    // udiag_states (all states)
	binary.NativeEndian.PutUint32(p[8:12], 0)            // udiag_ino (0 = dump all)
	binary.NativeEndian.PutUint32(p[12:16], udiagShowPeer) // udiag_show (UDIAG_SHOW_PEER)
	// p[16:24] udiag_cookie[2] = 0

	return buf
}

// parseUnixDiagResponse parses one Netlink datagram containing zero or more nlmsghdr records
// and inserts discovered AF_UNIX local_inode -> peer_inode mappings into peers.
func parseUnixDiagResponse(buf []byte, peers map[uint32]uint32) (done bool, err error) {
	off := 0
	for off+nlmsgHdrLen <= len(buf) {
		msgLen := int(binary.NativeEndian.Uint32(buf[off : off+4]))
		msgType := binary.NativeEndian.Uint16(buf[off+4 : off+6])

		if msgLen < nlmsgHdrLen || off+msgLen > len(buf) {
			return false, fmt.Errorf("procfs: malformed NETLINK_SOCK_DIAG nlmsg length %d (rem=%d)", msgLen, len(buf)-off)
		}
		payload := buf[off+nlmsgHdrLen : off+msgLen]

		switch msgType {
		case unix.NLMSG_NOOP:
			// Ignore padding messages.
		case unix.NLMSG_DONE:
			return true, nil
		case unix.NLMSG_ERROR:
			if len(payload) < 4 {
				return false, fmt.Errorf("procfs: truncated NLMSG_ERROR payload")
			}
			errnoVal := int32(binary.NativeEndian.Uint32(payload[0:4]))
			if errnoVal != 0 {
				return false, fmt.Errorf("procfs: NETLINK_SOCK_DIAG error: %w", syscall.Errno(-errnoVal))
			}
		case sockDiagByFamily:
			if len(payload) >= unixDiagMsgLen && payload[0] == unix.AF_UNIX {
				localIno := binary.NativeEndian.Uint32(payload[4:8])
				if localIno != 0 {
					if peerIno, ok := parseUnixDiagPeerAttr(payload[unixDiagMsgLen:]); ok && peerIno != 0 {
						peers[localIno] = peerIno
					}
				}
			}
		}

		step := nlmsgAlign(msgLen)
		if step <= 0 || off+step > len(buf) {
			break
		}
		off += step
	}
	return false, nil
}

func parseUnixDiagPeerAttr(attrs []byte) (uint32, bool) {
	off := 0
	for off+nlaHdrLen <= len(attrs) {
		nlaLen := int(binary.NativeEndian.Uint16(attrs[off : off+2]))
		nlaType := binary.NativeEndian.Uint16(attrs[off+2 : off+4])
		if nlaLen < nlaHdrLen || off+nlaLen > len(attrs) {
			break
		}
		if (nlaType&nlaTypeMask) == unixDiagPeer && nlaLen >= nlaHdrLen+4 {
			peerIno := binary.NativeEndian.Uint32(attrs[off+nlaHdrLen : off+nlaHdrLen+4])
			return peerIno, true
		}
		step := nlaAlign(nlaLen)
		if step <= 0 || off+step > len(attrs) {
			break
		}
		off += step
	}
	return 0, false
}

func parseSocketInode(linkTarget string) (uint32, bool) {
	const prefix = "socket:["
	if !strings.HasPrefix(linkTarget, prefix) || !strings.HasSuffix(linkTarget, "]") {
		return 0, false
	}
	numStr := linkTarget[len(prefix) : len(linkTarget)-1]
	v, err := strconv.ParseUint(numStr, 10, 32)
	if err != nil || v == 0 {
		return 0, false
	}
	return uint32(v), true
}

func nlmsgAlign(n int) int {
	return (n + 3) &^ 3
}

func nlaAlign(n int) int {
	return (n + 3) &^ 3
}
