package procfs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/totallynotzahar/unfairD/internal/config"
)

// Linux kernel scheduling policy constants (<linux/sched.h>).
const (
	SchedNormal       uint32 = 0
	SchedFIFO         uint32 = 1
	SchedRR           uint32 = 2
	SchedBatch        uint32 = 3
	SchedIdle         uint32 = 5
	SchedDeadline     uint32 = 6
	SchedResetOnFork  uint32 = 0x40000000
	schedPolicyMask   uint32 = ^SchedResetOnFork
)

// ThreadStat holds parsed scheduling metadata from /proc/<pid>/task/<tid>/stat.
type ThreadStat struct {
	PID        int              `json:"pid"`
	TID        int              `json:"tid"`
	Comm       string           `json:"comm"`
	State      string           `json:"state"`
	Nice       int              `json:"nice"`
	RTPriority int              `json:"rt_priority"`
	PolicyRaw  uint32           `json:"policy_raw"`
	Scheduler  config.Scheduler `json:"scheduler"`
}

// Reader abstracts /proc inspection so workers, enforcer, and compositor are unit-testable.
type Reader interface {
	ReadProcess(pid int) (config.ProcessIdentity, error)
	ListProcesses() ([]config.ProcessIdentity, error)
	ListThreads(pid int) ([]int, error)
	ReadThreadStat(pid, tid int) (ThreadStat, error)
	ListThreadStats(pid int) ([]ThreadStat, error)
}

// LinuxReader reads process and thread metadata from a Linux procfs mount.
type LinuxReader struct {
	Root string
}

// NewLinuxReader returns a Reader backed by /proc.
func NewLinuxReader() *LinuxReader {
	return &LinuxReader{Root: "/proc"}
}

// NewLinuxReaderAt returns a Reader backed by a custom procfs root (for tests).
func NewLinuxReaderAt(root string) *LinuxReader {
	return &LinuxReader{Root: root}
}

// ReadProcess reads comm, exe, and cmdline for a single PID.
func (r *LinuxReader) ReadProcess(pid int) (config.ProcessIdentity, error) {
	pidDir := filepath.Join(r.Root, strconv.Itoa(pid))

	commBytes, err := os.ReadFile(filepath.Join(pidDir, "comm"))
	if err != nil {
		return config.ProcessIdentity{}, err
	}
	comm := strings.TrimRight(string(commBytes), "\r\n")

	// /proc/<pid>/exe may fail with EACCES on kernel threads or unprivileged tests; treat as optional.
	exe, _ := os.Readlink(filepath.Join(pidDir, "exe"))

	cmdlineBytes, _ := os.ReadFile(filepath.Join(pidDir, "cmdline"))
	cmdline := formatCmdline(cmdlineBytes)

	return config.ProcessIdentity{
		PID:     pid,
		Comm:    comm,
		Exe:     exe,
		Cmdline: cmdline,
	}, nil
}

// ListProcesses performs a one-shot scan of all numeric PID directories in /proc.
// Used on daemon cold start, config reload, and Netlink ENOBUFS recovery.
func (r *LinuxReader) ListProcesses() ([]config.ProcessIdentity, error) {
	entries, err := os.ReadDir(r.Root)
	if err != nil {
		return nil, fmt.Errorf("procfs: read %s: %w", r.Root, err)
	}

	procs := make([]config.ProcessIdentity, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		proc, err := r.ReadProcess(pid)
		if err != nil {
			if IsNotExist(err) {
				continue
			}
			// Ignore transient permission errors on restricted processes during full scan.
			continue
		}
		procs = append(procs, proc)
	}
	return procs, nil
}

// ListThreads returns all numeric TIDs in /proc/<pid>/task sorted ascending.
func (r *LinuxReader) ListThreads(pid int) ([]int, error) {
	taskDir := filepath.Join(r.Root, strconv.Itoa(pid), "task")
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return nil, err
	}

	tids := make([]int, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tid, err := strconv.Atoi(e.Name())
		if err != nil || tid <= 0 {
			continue
		}
		tids = append(tids, tid)
	}
	slices.Sort(tids)
	return tids, nil
}

// ReadThreadStat reads and parses /proc/<pid>/task/<tid>/stat.
func (r *LinuxReader) ReadThreadStat(pid, tid int) (ThreadStat, error) {
	statPath := filepath.Join(r.Root, strconv.Itoa(pid), "task", strconv.Itoa(tid), "stat")
	data, err := os.ReadFile(statPath)
	if err != nil {
		return ThreadStat{}, err
	}
	return ParseStatLine(pid, string(data))
}

// ListThreadStats returns ThreadStat for all currently alive threads of pid.
// Threads that exit concurrently during enumeration are silently skipped.
func (r *LinuxReader) ListThreadStats(pid int) ([]ThreadStat, error) {
	tids, err := r.ListThreads(pid)
	if err != nil {
		return nil, err
	}
	stats := make([]ThreadStat, 0, len(tids))
	for _, tid := range tids {
		st, err := r.ReadThreadStat(pid, tid)
		if err != nil {
			if IsNotExist(err) {
				continue
			}
			return nil, err
		}
		stats = append(stats, st)
	}
	return stats, nil
}

// ParseStatLine parses a single /proc/<pid>/task/<tid>/stat line.
// Uses strings.LastIndexByte(line, ')') to safely handle thread names containing spaces or parentheses
// (common in .NET ThreadPool and JVM threads).
func ParseStatLine(pid int, line string) (ThreadStat, error) {
	line = strings.TrimSpace(line)
	openIdx := strings.IndexByte(line, '(')
	closeIdx := strings.LastIndexByte(line, ')')
	if openIdx <= 0 || closeIdx <= openIdx {
		return ThreadStat{}, fmt.Errorf("procfs: malformed stat line %q", line)
	}

	tid, err := strconv.Atoi(strings.TrimSpace(line[:openIdx]))
	if err != nil || tid <= 0 {
		return ThreadStat{}, fmt.Errorf("procfs: invalid tid in stat line: %w", err)
	}

	comm := line[openIdx+1 : closeIdx]
	rest := strings.Fields(line[closeIdx+1:])
	// Field 3 (state) is rest[0]; Field 41 (policy) is rest[38].
	if len(rest) < 39 {
		return ThreadStat{}, fmt.Errorf("procfs: stat line has %d fields after comm, need >= 39", len(rest))
	}

	niceVal, err := strconv.Atoi(rest[16]) // Field 19: nice
	if err != nil {
		return ThreadStat{}, fmt.Errorf("procfs: parse nice: %w", err)
	}
	rtPrio, err := strconv.Atoi(rest[37]) // Field 40: rt_priority
	if err != nil {
		return ThreadStat{}, fmt.Errorf("procfs: parse rt_priority: %w", err)
	}
	policyU64, err := strconv.ParseUint(rest[38], 10, 32) // Field 41: policy
	if err != nil {
		return ThreadStat{}, fmt.Errorf("procfs: parse policy: %w", err)
	}

	rawPolicy := uint32(policyU64)
	sched, _ := LinuxPolicyToScheduler(rawPolicy)

	return ThreadStat{
		PID:        pid,
		TID:        tid,
		Comm:       comm,
		State:      rest[0],
		Nice:       niceVal,
		RTPriority: rtPrio,
		PolicyRaw:  rawPolicy,
		Scheduler:  sched,
	}, nil
}

// LinuxPolicyToScheduler maps a Linux SCHED_* policy integer (ignoring SCHED_RESET_ON_FORK)
// to config.Scheduler. Returns false for unsupported policies such as SCHED_DEADLINE.
func LinuxPolicyToScheduler(raw uint32) (config.Scheduler, bool) {
	switch raw & schedPolicyMask {
	case SchedNormal:
		return config.SchedOther, true
	case SchedFIFO:
		return config.SchedFIFO, true
	case SchedRR:
		return config.SchedRR, true
	case SchedBatch:
		return config.SchedBatch, true
	case SchedIdle:
		return config.SchedIdle, true
	default:
		return "", false
	}
}

// SchedulerToLinuxPolicy maps config.Scheduler to its Linux SCHED_* constant.
func SchedulerToLinuxPolicy(s config.Scheduler) (uint32, error) {
	switch s {
	case config.SchedOther, "":
		return SchedNormal, nil
	case config.SchedFIFO:
		return SchedFIFO, nil
	case config.SchedRR:
		return SchedRR, nil
	case config.SchedBatch:
		return SchedBatch, nil
	case config.SchedIdle:
		return SchedIdle, nil
	default:
		return 0, fmt.Errorf("procfs: unsupported scheduler %q", s)
	}
}

// IsNotExist reports whether err indicates a vanished process or thread (ENOENT / ESRCH).
func IsNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.ENOENT)
}

func formatCmdline(raw []byte) string {
	raw = bytes.TrimRight(raw, "\x00")
	if len(raw) == 0 {
		return ""
	}
	return string(bytes.ReplaceAll(raw, []byte{0}, []byte{' '}))
}
