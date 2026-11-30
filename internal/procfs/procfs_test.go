package procfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/totallynotzahar/unfairD/internal/config"
)

func buildStatLineWithStart(tid int, comm string, nice, rtPrio int, policy uint32, startTicks uint64) string {
	// Fields 3..41 (39 fields total after "(comm)").
	fields := make([]string, 39)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0] = "S"                     // Field 3: state
	fields[15] = fmt.Sprint(20 + nice)  // Field 18: priority
	fields[16] = fmt.Sprint(nice)       // Field 19: nice
	fields[19] = fmt.Sprint(startTicks) // Field 22: starttime
	fields[37] = fmt.Sprint(rtPrio)     // Field 40: rt_priority
	fields[38] = fmt.Sprint(policy)     // Field 41: policy
	return fmt.Sprintf("%d (%s) %s\n", tid, comm, strings.Join(fields, " "))
}

func buildStatLine(tid int, comm string, nice, rtPrio int, policy uint32) string {
	return buildStatLineWithStart(tid, comm, nice, rtPrio, policy, 0)
}

func TestParseStatLineHandlesSpacesAndNestedParens(t *testing.T) {
	cases := []struct {
		name      string
		comm      string
		nice      int
		rtPrio    int
		policy    uint32
		wantSched config.Scheduler
	}{
		{
			name:      "dotnet thread with spaces and parens",
			comm:      ".NET ThreadPool (1) (worker)",
			nice:      -20,
			rtPrio:    0,
			policy:    SchedNormal,
			wantSched: config.SchedOther,
		},
		{
			name:      "jvm compiler thread with spaces",
			comm:      "C2 CompilerThread0 (JIT)",
			nice:      -9,
			rtPrio:    0,
			policy:    SchedNormal,
			wantSched: config.SchedOther,
		},
		{
			name:      "native audio FIFO 83",
			comm:      "PW-osu! (audio)",
			nice:      0,
			rtPrio:    83,
			policy:    SchedFIFO,
			wantSched: config.SchedFIFO,
		},
		{
			name:      "native engine RR 2",
			comm:      "osu! (engine)",
			nice:      0,
			rtPrio:    2,
			policy:    SchedRR,
			wantSched: config.SchedRR,
		},
		{
			name:      "shader compiler BATCH",
			comm:      "shader_c:sh0",
			nice:      19,
			rtPrio:    0,
			policy:    SchedBatch,
			wantSched: config.SchedBatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			line := buildStatLine(143471, tc.comm, tc.nice, tc.rtPrio, tc.policy)
			st, err := ParseStatLine(143470, line)
			if err != nil {
				t.Fatalf("ParseStatLine: %v", err)
			}
			if st.TID != 143471 || st.Comm != tc.comm {
				t.Fatalf("got tid=%d comm=%q, want tid=143471 comm=%q", st.TID, st.Comm, tc.comm)
			}
			if st.Scheduler != tc.wantSched || st.Nice != tc.nice || st.RTPriority != tc.rtPrio {
				t.Fatalf("got sched=%s nice=%d rt=%d, want sched=%s nice=%d rt=%d",
					st.Scheduler, st.Nice, st.RTPriority, tc.wantSched, tc.nice, tc.rtPrio)
			}
		})
	}
}

func TestLinuxReaderMockProcTree(t *testing.T) {
	root := t.TempDir()
	pidDir := filepath.Join(root, "4242")
	task1 := filepath.Join(pidDir, "task", "4242")
	task2 := filepath.Join(pidDir, "task", "4243")
	if err := os.MkdirAll(task1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "comm"), []byte("osu!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "cmdline"), []byte("/opt/osu/osu!\x00--wayland\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task1, "stat"), []byte(buildStatLine(4242, "osu!", -20, 0, SchedNormal)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(task2, "stat"), []byte(buildStatLine(4243, ".NET (Audio)", 0, 83, SchedFIFO)), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewLinuxReaderAt(root)
	procs, err := r.ListProcesses()
	if err != nil {
		t.Fatalf("ListProcesses: %v", err)
	}
	if len(procs) != 1 || procs[0].Comm != "osu!" || procs[0].Cmdline != "/opt/osu/osu! --wayland" {
		t.Fatalf("unexpected procs: %+v", procs)
	}

	stats, err := r.ListThreadStats(4242)
	if err != nil {
		t.Fatalf("ListThreadStats: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("expected 2 thread stats, got %d", len(stats))
	}
	if stats[1].Scheduler != config.SchedFIFO || stats[1].RTPriority != 83 {
		t.Fatalf("unexpected thread 2 stat: %+v", stats[1])
	}
}

func TestLiveSelfStat(t *testing.T) {
	r := NewLinuxReader()
	pid := os.Getpid()
	st, err := r.ReadThreadStat(pid, pid)
	if err != nil {
		t.Fatalf("ReadThreadStat(self): %v", err)
	}
	if st.TID != pid || st.Scheduler == "" {
		t.Fatalf("unexpected self ThreadStat: %+v", st)
	}
	age, err := r.ProcessAge(pid)
	if err != nil {
		t.Fatalf("ProcessAge(self): %v", err)
	}
	if age < 0 || age > 24*time.Hour {
		t.Fatalf("unexpected self ProcessAge: %v", age)
	}
}

func TestProcessAgeFromMockProcTree(t *testing.T) {
	root := t.TempDir()
	pidDir := filepath.Join(root, "777")
	if err := os.MkdirAll(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// System uptime = 1000.50s; process started at tick 98500 (985.00s at 100 Hz) -> age = 15.5s.
	if err := os.WriteFile(filepath.Join(root, "uptime"), []byte("1000.50 4000.00\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pidDir, "stat"), []byte(buildStatLineWithStart(777, "osu!", -20, 0, SchedNormal, 98500)), 0o644); err != nil {
		t.Fatal(err)
	}

	r := NewLinuxReaderAt(root)
	age, err := r.ProcessAge(777)
	if err != nil {
		t.Fatalf("ProcessAge: %v", err)
	}
	want := 15500 * time.Millisecond
	if age < want-5*time.Millisecond || age > want+5*time.Millisecond {
		t.Fatalf("ProcessAge = %v, want ~%v", age, want)
	}
}
