package sensors

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// Linux Netlink Connector process events constants (<linux/connector.h>, <linux/cn_proc.h>).
const (
	CNIdxProc uint32 = 0x1
	CNValProc uint32 = 0x1

	ProcCNMcastListen uint32 = 1
	ProcCNMcastIgnore uint32 = 2

	ProcEventWhatNone uint32 = 0x00000000
	ProcEventWhatFork uint32 = 0x00000001
	ProcEventWhatExec uint32 = 0x00000002
	ProcEventWhatExit uint32 = 0x80000000

	nlmsgHdrSize = 16
	cnMsgHdrSize = 20
	procEvHdrSz  = 16

	// DefaultNetlinkRecvBuf requests a 4 MiB socket receive buffer to reduce ENOBUFS drops.
	DefaultNetlinkRecvBuf = 4 * 1024 * 1024
)

// ProcEventKind categorizes kernel process lifecycle events.
type ProcEventKind string

const (
	ProcEventExec   ProcEventKind = "exec"
	ProcEventFork   ProcEventKind = "fork"
	ProcEventExit   ProcEventKind = "exit"
	ProcEventResync ProcEventKind = "resync"
)

// ProcEvent is a normalized process/thread event emitted by a ProcessSource.
//
// In Linux CN_IDX_PROC (cn_proc.h):
//   - PID corresponds to kernel TGID (userspace process ID).
//   - TID corresponds to kernel pid (thread ID).
type ProcEvent struct {
	Kind      ProcEventKind
	PID       int // TGID (userspace process ID)
	TID       int // Kernel pid (thread ID)
	ParentPID int // Parent TGID (populated for ProcEventFork / ProcEventExit)
	ParentTID int // Parent TID (populated for ProcEventFork / ProcEventExit)
	ExitCode  uint32
	Reason    string // Optional diagnostic detail (e.g. "ENOBUFS")
}

// IsProcessExit reports whether ev represents exit of a thread group leader (whole process),
// as opposed to an auxiliary worker thread exiting in .NET / JVM / native thread pools.
func (e ProcEvent) IsProcessExit() bool {
	return e.Kind == ProcEventExit && e.PID > 0 && e.TID == e.PID
}

// ProcessSource streams kernel process lifecycle events into out until ctx is cancelled.
type ProcessSource interface {
	Run(ctx context.Context, out chan<- ProcEvent) error
}

// NetlinkProcSensor subscribes to Linux NETLINK_CONNECTOR CN_IDX_PROC events.
type NetlinkProcSensor struct {
	RecvBufBytes int
	seq          atomic.Uint32
}

// NewNetlinkProcSensor creates a Netlink process event sensor with a 4 MiB receive buffer.
func NewNetlinkProcSensor() *NetlinkProcSensor {
	return &NetlinkProcSensor{
		RecvBufBytes: DefaultNetlinkRecvBuf,
	}
}

// Run opens a non-blocking NETLINK_CONNECTOR socket, subscribes to PROC_CN_MCAST_LISTEN,
// and forwards EXEC/FORK/EXIT/RESYNC events into out until ctx is cancelled.
// Uses an eventfd + poll loop so cancellation terminates cleanly with zero polling overhead.
func (s *NetlinkProcSensor) Run(ctx context.Context, out chan<- ProcEvent) error {
	nlFd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.NETLINK_CONNECTOR)
	if err != nil {
		return fmt.Errorf("netlink: open socket: %w", err)
	}
	defer unix.Close(nlFd)

	bufSize := s.RecvBufBytes
	if bufSize <= 0 {
		bufSize = DefaultNetlinkRecvBuf
	}
	// Prefer SO_RCVBUFFORCE (honored with CAP_NET_ADMIN even above rmem_max), fallback to SO_RCVBUF.
	if err := unix.SetsockoptInt(nlFd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, bufSize); err != nil {
		_ = unix.SetsockoptInt(nlFd, unix.SOL_SOCKET, unix.SO_RCVBUF, bufSize)
	}

	bindAddr := &unix.SockaddrNetlink{
		Family: unix.AF_NETLINK,
		Groups: CNIdxProc,
		Pid:    uint32(os.Getpid()),
	}
	if err := unix.Bind(nlFd, bindAddr); err != nil {
		return fmt.Errorf("netlink: bind CN_IDX_PROC: %w", err)
	}

	if err := s.sendMcastOp(nlFd, ProcCNMcastListen); err != nil {
		return fmt.Errorf("netlink: subscribe PROC_CN_MCAST_LISTEN: %w", err)
	}
	defer func() {
		_ = s.sendMcastOp(nlFd, ProcCNMcastIgnore)
	}()

	wakeFd, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("netlink: create eventfd: %w", err)
	}
	defer unix.Close(wakeFd)

	doneCh := make(chan struct{})
	defer close(doneCh)

	go func() {
		select {
		case <-ctx.Done():
			var one [8]byte
			one[0] = 1
			_, _ = unix.Write(wakeFd, one[:])
		case <-doneCh:
		}
	}()

	buf := make([]byte, 64*1024)
	pollFds := []unix.PollFd{
		{Fd: int32(nlFd), Events: unix.POLLIN},
		{Fd: int32(wakeFd), Events: unix.POLLIN},
	}

	for {
		if ctx.Err() != nil {
			return nil
		}

		pollFds[0].Revents = 0
		pollFds[1].Revents = 0

		n, err := unix.Poll(pollFds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("netlink: poll: %w", err)
		}
		if n == 0 {
			continue
		}
		if pollFds[1].Revents != 0 || ctx.Err() != nil {
			return nil
		}
		if pollFds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 && pollFds[0].Revents&unix.POLLIN == 0 {
			// Check socket error (e.g., ENOBUFS surfaced via POLLERR) by reading.
			if !s.drainSocket(ctx, nlFd, buf, out) {
				return nil
			}
			continue
		}
		if pollFds[0].Revents&unix.POLLIN != 0 {
			if !s.drainSocket(ctx, nlFd, buf, out) {
				return nil
			}
		}
	}
}

// drainSocket reads all currently buffered Netlink messages until EAGAIN/EWOULDBLOCK.
// Returns false if ctx was cancelled.
func (s *NetlinkProcSensor) drainSocket(ctx context.Context, nlFd int, buf []byte, out chan<- ProcEvent) bool {
	resyncSentThisBurst := false

	for {
		if ctx.Err() != nil {
			return false
		}

		n, from, err := unix.Recvfrom(nlFd, buf, 0)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
				return true
			}
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.ENOBUFS) {
				// Emit at most one resync per burst so the dispatcher triggers a clean /proc scan
				// without stalling Netlink draining.
				if !resyncSentThisBurst {
					resyncSentThisBurst = true
					ev := ProcEvent{Kind: ProcEventResync, Reason: "ENOBUFS"}
					select {
					case out <- ev:
					case <-ctx.Done():
						return false
					default:
						// Channel full; dispatcher already has work queued, retry on next event if needed.
					}
				}
				continue
			}
			// Transient error: continue polling unless context is cancelled.
			return ctx.Err() == nil
		}

		// Security check: only trust messages originating from the kernel (nl_pid == 0).
		if sa, ok := from.(*unix.SockaddrNetlink); ok && sa.Pid != 0 {
			continue
		}

		events := ParseNetlinkPacket(buf[:n])
		for _, ev := range events {
			if ev.Kind == ProcEventFork {
				// Non-blocking for high-frequency FORK events so Netlink reading never stalls.
				select {
				case out <- ev:
				default:
				}
				continue
			}

			select {
			case out <- ev:
			case <-ctx.Done():
				return false
			}
		}
	}
}

func (s *NetlinkProcSensor) sendMcastOp(nlFd int, op uint32) error {
	pkt := BuildMcastOpMessage(uint32(os.Getpid()), s.seq.Add(1), op)
	dst := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	return unix.Sendto(nlFd, pkt, 0, dst)
}

// BuildMcastOpMessage constructs the binary NETLINK_CONNECTOR subscription packet
// (nlmsghdr + cn_msg + proc_cn_mcast_op).
func BuildMcastOpMessage(pid, seq, op uint32) []byte {
	totalLen := nlmsgHdrSize + cnMsgHdrSize + 4
	buf := make([]byte, totalLen)

	// nlmsghdr
	binary.NativeEndian.PutUint32(buf[0:4], uint32(totalLen))
	binary.NativeEndian.PutUint16(buf[4:6], unix.NLMSG_DONE)
	binary.NativeEndian.PutUint16(buf[6:8], 0)
	binary.NativeEndian.PutUint32(buf[8:12], seq)
	binary.NativeEndian.PutUint32(buf[12:16], pid)

	// cn_msg
	cn := buf[nlmsgHdrSize:]
	binary.NativeEndian.PutUint32(cn[0:4], CNIdxProc)
	binary.NativeEndian.PutUint32(cn[4:8], CNValProc)
	binary.NativeEndian.PutUint32(cn[8:12], seq)
	binary.NativeEndian.PutUint32(cn[12:16], 0) // ack
	binary.NativeEndian.PutUint16(cn[16:18], 4) // len(proc_cn_mcast_op)
	binary.NativeEndian.PutUint16(cn[18:20], 0) // flags

	// proc_cn_mcast_op
	binary.NativeEndian.PutUint32(buf[nlmsgHdrSize+cnMsgHdrSize:], op)
	return buf
}

// ParseNetlinkPacket decodes one or more aligned Netlink connector messages from raw bytes
// and extracts FORK, EXEC, and EXIT process events.
func ParseNetlinkPacket(data []byte) []ProcEvent {
	var events []ProcEvent
	offset := 0

	for offset+nlmsgHdrSize <= len(data) {
		msgLen := int(binary.NativeEndian.Uint32(data[offset : offset+4]))
		msgType := binary.NativeEndian.Uint16(data[offset+4 : offset+6])
		if msgLen < nlmsgHdrSize || offset+msgLen > len(data) {
			break
		}

		// Connector notifications arrive with NLMSG_DONE (3). Ignore NOOP/ERROR/OVERRUN.
		if msgType == unix.NLMSG_DONE {
			payload := data[offset+nlmsgHdrSize : offset+msgLen]
			if ev, ok := parseConnectorPayload(payload); ok {
				events = append(events, ev)
			}
		}

		aligned := nlmsgAlign(msgLen)
		if aligned <= 0 {
			break
		}
		offset += aligned
	}

	return events
}

func parseConnectorPayload(payload []byte) (ProcEvent, bool) {
	if len(payload) < cnMsgHdrSize+procEvHdrSz {
		return ProcEvent{}, false
	}

	idx := binary.NativeEndian.Uint32(payload[0:4])
	val := binary.NativeEndian.Uint32(payload[4:8])
	if idx != CNIdxProc || val != CNValProc {
		return ProcEvent{}, false
	}

	cnLen := int(binary.NativeEndian.Uint16(payload[16:18]))
	evBytes := payload[cnMsgHdrSize:]
	if cnLen > 0 && cnLen <= len(evBytes) {
		evBytes = evBytes[:cnLen]
	}
	if len(evBytes) < procEvHdrSz {
		return ProcEvent{}, false
	}

	what := binary.NativeEndian.Uint32(evBytes[0:4])
	body := evBytes[procEvHdrSz:]

	switch what {
	case ProcEventWhatFork:
		// struct fork_proc_event { parent_pid, parent_tgid, child_pid, child_tgid }
		if len(body) < 16 {
			return ProcEvent{}, false
		}
		parentTID := int(int32(binary.NativeEndian.Uint32(body[0:4])))
		parentPID := int(int32(binary.NativeEndian.Uint32(body[4:8])))
		childTID := int(int32(binary.NativeEndian.Uint32(body[8:12])))
		childPID := int(int32(binary.NativeEndian.Uint32(body[12:16])))
		return ProcEvent{
			Kind:      ProcEventFork,
			PID:       childPID,
			TID:       childTID,
			ParentPID: parentPID,
			ParentTID: parentTID,
		}, true

	case ProcEventWhatExec:
		// struct exec_proc_event { process_pid, process_tgid }
		if len(body) < 8 {
			return ProcEvent{}, false
		}
		tid := int(int32(binary.NativeEndian.Uint32(body[0:4])))
		pid := int(int32(binary.NativeEndian.Uint32(body[4:8])))
		return ProcEvent{
			Kind: ProcEventExec,
			PID:  pid,
			TID:  tid,
		}, true

	case ProcEventWhatExit:
		// struct exit_proc_event { process_pid, process_tgid, exit_code, exit_signal, parent_pid, parent_tgid }
		if len(body) < 16 {
			return ProcEvent{}, false
		}
		tid := int(int32(binary.NativeEndian.Uint32(body[0:4])))
		pid := int(int32(binary.NativeEndian.Uint32(body[4:8])))
		exitCode := binary.NativeEndian.Uint32(body[8:12])
		var parentTID, parentPID int
		if len(body) >= 24 {
			parentTID = int(int32(binary.NativeEndian.Uint32(body[16:20])))
			parentPID = int(int32(binary.NativeEndian.Uint32(body[20:24])))
		}
		return ProcEvent{
			Kind:      ProcEventExit,
			PID:       pid,
			TID:       tid,
			ParentPID: parentPID,
			ParentTID: parentTID,
			ExitCode:  exitCode,
		}, true

	default:
		return ProcEvent{}, false
	}
}

func nlmsgAlign(n int) int {
	return (n + 3) &^ 3
}
