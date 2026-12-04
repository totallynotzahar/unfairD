package procfs

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/totallynotzahar/unfairD/internal/config"
)

const (
	defaultClockTicks        uint64 = 100 // Linux USER_HZ fallback when AT_CLKTCK is unavailable
	auxvATClkTck             uint64 = 17  // <linux/auxvec.h> AT_CLKTCK
	maxGamemodeAncestorDepth        = 8   // covers Steam -> reaper -> pv-wrap -> srt-bwrap -> proton -> wine -> game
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
	PID            int              `json:"pid"`
	TID            int              `json:"tid"`
	PPID           int              `json:"ppid,omitempty"`
	Comm           string           `json:"comm"`
	State          string           `json:"state"`
	Nice           int              `json:"nice"`
	StartTimeTicks uint64           `json:"start_time_ticks,omitempty"`
	RTPriority     int              `json:"rt_priority"`
	PolicyRaw      uint32           `json:"policy_raw"`
	Scheduler      config.Scheduler `json:"scheduler"`
}

// Reader abstracts /proc inspection so workers, enforcer, and compositor are unit-testable.
type Reader interface {
	ReadProcess(pid int) (config.ProcessIdentity, error)
	ListProcesses() ([]config.ProcessIdentity, error)
	ListThreads(pid int) ([]int, error)
	ReadThreadStat(pid, tid int) (ThreadStat, error)
	ListThreadStats(pid int) ([]ThreadStat, error)
}

// AgeReader is an optional extension to Reader for querying process age from /proc/<pid>/stat
// (field 22 starttime) and /proc/uptime so cold-start resyncs can skip rt_delay_ms on old processes.
type AgeReader interface {
	ProcessAge(pid int) (time.Duration, error)
}

// GamemodeDetection describes a detected gamemoded / gamemoderun wrapper on a process
// or one of its live wrapper ancestors.
type GamemodeDetection struct {
	Detected    bool   `json:"detected"`
	Source      string `json:"source,omitempty"`
	AncestorPID int    `json:"ancestor_pid,omitempty"`
}

// GamemodeDetector is an optional extension to Reader for detecting whether a process
// (or a live ancestor wrapper such as Steam reaper / shell script) was launched via
// gamemoderun / libgamemodeauto.so.
type GamemodeDetector interface {
	DetectGamemode(pid int) (GamemodeDetection, error)
}

// LinuxReader reads process and thread metadata from a Linux procfs mount.
type LinuxReader struct {
	Root       string
	ClockTicks uint64         // ticks per second (USER_HZ); defaults to AT_CLKTCK / 100
	UnixPeers  UnixPeerDumper // optional override for NETLINK_SOCK_DIAG AF_UNIX peer lookup (tests)
}

// NewLinuxReader returns a Reader backed by /proc.
func NewLinuxReader() *LinuxReader {
	return &LinuxReader{
		Root:       "/proc",
		ClockTicks: detectClockTicks("/proc/self/auxv"),
	}
}

// NewLinuxReaderAt returns a Reader backed by a custom procfs root (for tests).
func NewLinuxReaderAt(root string) *LinuxReader {
	return &LinuxReader{
		Root:       root,
		ClockTicks: defaultClockTicks,
	}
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

	ppidVal, err := strconv.Atoi(rest[1]) // Field 4: ppid
	if err != nil {
		return ThreadStat{}, fmt.Errorf("procfs: parse ppid: %w", err)
	}
	niceVal, err := strconv.Atoi(rest[16]) // Field 19: nice
	if err != nil {
		return ThreadStat{}, fmt.Errorf("procfs: parse nice: %w", err)
	}
	startTicks, err := strconv.ParseUint(rest[19], 10, 64) // Field 22: starttime
	if err != nil {
		return ThreadStat{}, fmt.Errorf("procfs: parse starttime: %w", err)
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
		PID:            pid,
		TID:            tid,
		PPID:           ppidVal,
		Comm:           comm,
		State:          rest[0],
		Nice:           niceVal,
		StartTimeTicks: startTicks,
		RTPriority:     rtPrio,
		PolicyRaw:      rawPolicy,
		Scheduler:      sched,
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

// ReadUptime reads system uptime from <Root>/uptime.
func (r *LinuxReader) ReadUptime() (time.Duration, error) {
	raw, err := os.ReadFile(filepath.Join(r.Root, "uptime"))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0, fmt.Errorf("procfs: empty uptime file")
	}
	sec, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || sec < 0 {
		return 0, fmt.Errorf("procfs: invalid uptime %q: %w", fields[0], err)
	}
	return time.Duration(sec * float64(time.Second)), nil
}

// ProcessAge computes how long pid has been running from /proc/<pid>/stat starttime and /proc/uptime.
func (r *LinuxReader) ProcessAge(pid int) (time.Duration, error) {
	statPath := filepath.Join(r.Root, strconv.Itoa(pid), "stat")
	data, err := os.ReadFile(statPath)
	if err != nil {
		return 0, err
	}
	st, err := ParseStatLine(pid, string(data))
	if err != nil {
		return 0, err
	}
	uptime, err := r.ReadUptime()
	if err != nil {
		return 0, err
	}
	hz := r.ClockTicks
	if hz == 0 {
		hz = defaultClockTicks
	}
	startDur := time.Duration(float64(st.StartTimeTicks) / float64(hz) * float64(time.Second))
	age := uptime - startDur
	if age < 0 {
		age = 0
	}
	return age, nil
}

func detectClockTicks(auxvPath string) uint64 {
	raw, err := os.ReadFile(auxvPath)
	if err != nil {
		return defaultClockTicks
	}
	wordSize := int(unsafe.Sizeof(uintptr(0)))
	entrySize := wordSize * 2
	if entrySize == 0 || len(raw) < entrySize {
		return defaultClockTicks
	}
	for off := 0; off+entrySize <= len(raw); off += entrySize {
		var key, val uint64
		if wordSize == 8 {
			key = binary.NativeEndian.Uint64(raw[off : off+8])
			val = binary.NativeEndian.Uint64(raw[off+8 : off+16])
		} else {
			key = uint64(binary.NativeEndian.Uint32(raw[off : off+4]))
			val = uint64(binary.NativeEndian.Uint32(raw[off+4 : off+8]))
		}
		if key == 0 {
			break
		}
		if key == auxvATClkTck && val > 0 {
			return val
		}
	}
	return defaultClockTicks
}

func formatCmdline(raw []byte) string {
	raw = bytes.TrimRight(raw, "\x00")
	if len(raw) == 0 {
		return ""
	}
	return string(bytes.ReplaceAll(raw, []byte{0}, []byte{' '}))
}

// DetectGamemode checks whether pid (or one of its live wrapper ancestors up to
// maxGamemodeAncestorDepth hops) was launched via gamemoderun / libgamemodeauto.so.
//
// Strictly matches libgamemodeauto.so* (NOT bare libgamemode.so*) so tools like
// MangoHud that merely dlopen libgamemode.so to query status never trigger false positives.
// Checks /proc/<pid>/maps (readable by User=unfaird via CAP_SYS_PTRACE) and best-effort
// /proc/<pid>/environ LD_PRELOAD (ignoring EACCES on 0400 cross-user environ files).
func (r *LinuxReader) DetectGamemode(pid int) (GamemodeDetection, error) {
	if pid <= 0 {
		return GamemodeDetection{}, nil
	}
	if lib, ok := r.findGamemodeInMaps(pid); ok {
		return GamemodeDetection{
			Detected: true,
			Source:   "maps: " + lib,
		}, nil
	}
	if lib, ok := r.findGamemodeInEnviron(pid); ok {
		return GamemodeDetection{
			Detected: true,
			Source:   "LD_PRELOAD: " + lib,
		}, nil
	}

	visited := map[int]struct{}{pid: {}}
	cur := pid
	for depth := 0; depth < maxGamemodeAncestorDepth; depth++ {
		ppid, _, err := r.readPIDParent(cur)
		if err != nil || ppid <= 1 {
			break
		}
		if _, seen := visited[ppid]; seen {
			break
		}
		visited[ppid] = struct{}{}

		_, comm, _ := r.readPIDParent(ppid)
		label := fmt.Sprintf("ancestor PID %d", ppid)
		if comm != "" {
			label = fmt.Sprintf("ancestor PID %d (%s)", ppid, comm)
		}

		if lib, ok := r.findGamemodeInMaps(ppid); ok {
			return GamemodeDetection{
				Detected:    true,
				Source:      label + " maps: " + lib,
				AncestorPID: ppid,
			}, nil
		}
		if lib, ok := r.findGamemodeInEnviron(ppid); ok {
			return GamemodeDetection{
				Detected:    true,
				Source:      label + " LD_PRELOAD: " + lib,
				AncestorPID: ppid,
			}, nil
		}
		cur = ppid
	}
	return GamemodeDetection{}, nil
}

func (r *LinuxReader) readPIDParent(pid int) (ppid int, comm string, err error) {
	statPath := filepath.Join(r.Root, strconv.Itoa(pid), "stat")
	data, err := os.ReadFile(statPath)
	if err != nil {
		return 0, "", err
	}
	st, err := ParseStatLine(pid, string(data))
	if err != nil {
		return 0, "", err
	}
	return st.PPID, st.Comm, nil
}

func (r *LinuxReader) findGamemodeInMaps(pid int) (string, bool) {
	f, err := os.Open(filepath.Join(r.Root, strconv.Itoa(pid), "maps"))
	if err != nil {
		return "", false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 512*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !containsFoldASCII(line, "libgamemodeauto.so") {
			continue
		}
		path := parseMapsPathname(line)
		if lib, ok := matchGamemodeAutoLib(path); ok {
			return lib, true
		}
	}
	return "", false
}

func (r *LinuxReader) findGamemodeInEnviron(pid int) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(r.Root, strconv.Itoa(pid), "environ"))
	if err != nil || len(raw) == 0 {
		return "", false
	}
	return findGamemodeInEnvironBytes(raw)
}

func findGamemodeInEnvironBytes(raw []byte) (string, bool) {
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if !bytes.HasPrefix(entry, []byte("LD_PRELOAD=")) {
			continue
		}
		val := string(entry[len("LD_PRELOAD="):])
		tokens := strings.FieldsFunc(val, func(r rune) bool {
			return r == ':' || r == ' ' || r == '\t'
		})
		for _, tok := range tokens {
			if lib, ok := matchGamemodeAutoLib(tok); ok {
				return lib, true
			}
		}
	}
	return "", false
}

// parseMapsPathname extracts the optional 6th field (pathname) from a /proc/<pid>/maps line,
// preserving spaces inside file paths.
func parseMapsPathname(line string) string {
	i := 0
	n := len(line)
	for field := 0; field < 5; field++ {
		for i < n && (line[i] == ' ' || line[i] == '\t') {
			i++
		}
		if i >= n {
			return ""
		}
		for i < n && line[i] != ' ' && line[i] != '\t' {
			i++
		}
	}
	for i < n && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	if i >= n {
		return ""
	}
	return strings.TrimSpace(line[i:])
}

func matchGamemodeAutoLib(token string) (string, bool) {
	token = strings.TrimSpace(token)
	token = strings.TrimSuffix(token, " (deleted)")
	if token == "" {
		return "", false
	}
	base := filepath.Base(token)
	lower := strings.ToLower(base)
	if lower == "libgamemodeauto.so" || strings.HasPrefix(lower, "libgamemodeauto.so.") {
		return base, true
	}
	return "", false
}

func containsFoldASCII(s, substr string) bool {
	if len(substr) == 0 {
		return true
	}
	if len(s) < len(substr) {
		return false
	}
	return strings.Contains(strings.ToLower(s), substr)
}
