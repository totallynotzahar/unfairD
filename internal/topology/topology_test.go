package topology

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func writeSysFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func TestParseAndFormatCPUList(t *testing.T) {
	got, err := ParseCPUList("0-3,6,8-10,6")
	if err != nil {
		t.Fatalf("ParseCPUList unexpected error: %v", err)
	}
	want := []int{0, 1, 2, 3, 6, 8, 9, 10}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseCPUList = %v, want %v", got, want)
	}
	if formatted := FormatCPUList(got); formatted != "0-3,6,8-10" {
		t.Fatalf("FormatCPUList = %q, want %q", formatted, "0-3,6,8-10")
	}

	if _, err := ParseCPUList("5-2"); err == nil {
		t.Fatalf("expected error for inverted range 5-2")
	}
}

func TestDiscoverIntelHybridPMU(t *testing.T) {
	root := t.TempDir()
	writeSysFile(t, root, "devices/system/cpu/online", "0-11")
	writeSysFile(t, root, "devices/cpu_core/cpus", "0-7")
	writeSysFile(t, root, "devices/cpu_atom/cpus", "8-11")

	// 4 P-cores with HT (0-1, 2-3, 4-5, 6-7) + 4 E-cores (8..11), uniform cpu_capacity=1024.
	for i := 0; i < 8; i++ {
		pairStart := (i / 2) * 2
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cpu_capacity", i), "1024")
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cpufreq/cpuinfo_max_freq", i), "4800000")
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/topology/thread_siblings_list", i), fmt.Sprintf("%d-%d", pairStart, pairStart+1))
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cache/index3/shared_cpu_list", i), "0-11")
	}
	for i := 8; i < 12; i++ {
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cpu_capacity", i), "1024")
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cpufreq/cpuinfo_max_freq", i), "3600000")
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/topology/thread_siblings_list", i), fmt.Sprintf("%d", i))
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cache/index3/shared_cpu_list", i), "0-11")
	}

	topo, err := DiscoverFrom(root)
	if err != nil {
		t.Fatalf("DiscoverFrom: %v", err)
	}
	if topo.DetectionMethod != "intel_pmu" {
		t.Fatalf("DetectionMethod = %q, want intel_pmu", topo.DetectionMethod)
	}
	if !topo.Hybrid {
		t.Fatalf("expected Hybrid = true")
	}
	if !slices.Equal(topo.PCoresAll, []int{0, 1, 2, 3, 4, 5, 6, 7}) {
		t.Fatalf("PCoresAll = %v", topo.PCoresAll)
	}
	if !slices.Equal(topo.PCoresPhys, []int{0, 2, 4, 6}) {
		t.Fatalf("PCoresPhys = %v, want [0 2 4 6]", topo.PCoresPhys)
	}
	if !slices.Equal(topo.ECores, []int{8, 9, 10, 11}) {
		t.Fatalf("ECores = %v, want [8 9 10 11]", topo.ECores)
	}

	cpus, warnings, err := topo.Resolve(RolePCoresPhys)
	if err != nil {
		t.Fatalf("Resolve(p_cores_phys): %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if !slices.Equal(cpus, []int{0, 2, 4, 6}) {
		t.Fatalf("resolved p_cores_phys = %v", cpus)
	}
}

func TestDiscoverHomogeneousRyzenSMT(t *testing.T) {
	root := t.TempDir()
	writeSysFile(t, root, "devices/system/cpu/online", "0-7")

	// 4 physical cores, SMT pairs (0,4), (1,5), (2,6), (3,7) — typical AMD numbering.
	for i := 0; i < 4; i++ {
		sib := fmt.Sprintf("%d,%d", i, i+4)
		for _, id := range []int{i, i + 4} {
			writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cpufreq/cpuinfo_max_freq", id), "5100000")
			writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/topology/thread_siblings_list", id), sib)
		}
	}

	topo, err := DiscoverFrom(root)
	if err != nil {
		t.Fatalf("DiscoverFrom: %v", err)
	}
	if topo.DetectionMethod != "homogeneous" {
		t.Fatalf("DetectionMethod = %q, want homogeneous", topo.DetectionMethod)
	}
	if topo.Hybrid {
		t.Fatalf("expected Hybrid = false")
	}
	if !slices.Equal(topo.PCoresPhys, []int{0, 1, 2, 3}) {
		t.Fatalf("PCoresPhys = %v, want [0 1 2 3]", topo.PCoresPhys)
	}

	eCPUs, warnings, err := topo.Resolve(RoleECores)
	if err != nil {
		t.Fatalf("Resolve(e_cores): %v", err)
	}
	if !slices.Equal(eCPUs, topo.All) {
		t.Fatalf("expected e_cores fallback to all CPUs, got %v", eCPUs)
	}
	if len(warnings) == 0 {
		t.Fatalf("expected fallback warning on homogeneous CPU")
	}
}

func TestDiscoverCapacityAsymmetryAndSingleCPUWarning(t *testing.T) {
	root := t.TempDir()
	writeSysFile(t, root, "devices/system/cpu/online", "0-3")

	// 1 big core + 3 little cores (tests capacity tier + single-CPU scx_lavd warning).
	writeSysFile(t, root, "devices/system/cpu/cpu0/cpu_capacity", "1024")
	writeSysFile(t, root, "devices/system/cpu/cpu0/topology/thread_siblings_list", "0")
	for i := 1; i < 4; i++ {
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/cpu_capacity", i), "512")
		writeSysFile(t, root, fmt.Sprintf("devices/system/cpu/cpu%d/topology/thread_siblings_list", i), fmt.Sprintf("%d", i))
	}

	topo, err := DiscoverFrom(root)
	if err != nil {
		t.Fatalf("DiscoverFrom: %v", err)
	}
	if topo.DetectionMethod != "cpu_capacity" {
		t.Fatalf("DetectionMethod = %q, want cpu_capacity", topo.DetectionMethod)
	}
	cpus, warnings, err := topo.Resolve(RolePCoresPhys)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !slices.Equal(cpus, []int{0}) {
		t.Fatalf("cpus = %v, want [0]", cpus)
	}
	if len(warnings) == 0 {
		t.Fatalf("expected single-CPU warning for scx_lavd")
	}
}

func TestDiscoverLiveHostSysfs(t *testing.T) {
	topo, err := Discover()
	if err != nil {
		t.Fatalf("Discover() on live /sys failed: %v", err)
	}
	if len(topo.All) == 0 || len(topo.PCoresPhys) == 0 {
		t.Fatalf("unexpected empty live topology: %+v", topo)
	}
	t.Logf("live topology: method=%s hybrid=%v all=%s p_all=%s p_phys=%s e=%s",
		topo.DetectionMethod,
		topo.Hybrid,
		FormatCPUList(topo.All),
		FormatCPUList(topo.PCoresAll),
		FormatCPUList(topo.PCoresPhys),
		FormatCPUList(topo.ECores),
	)
}
