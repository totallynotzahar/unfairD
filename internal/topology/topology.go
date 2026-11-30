package topology

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Role represents a hardware-agnostic semantic CPU affinity group.
type Role string

const (
	RoleAll        Role = "all"
	RolePCoresAll  Role = "p_cores_all"
	RolePCoresPhys Role = "p_cores_phys"
	RoleECores     Role = "e_cores"
)

// IsValidRole reports whether role is one of the supported semantic CPU roles.
func IsValidRole(role Role) bool {
	switch role {
	case RoleAll, RolePCoresAll, RolePCoresPhys, RoleECores:
		return true
	default:
		return false
	}
}

// CPUInfo holds per-logical-CPU topology metadata read from sysfs.
type CPUInfo struct {
	ID           int   `json:"id"`
	CoreID       int   `json:"core_id"`
	PackageID    int   `json:"package_id"`
	Capacity     int   `json:"capacity,omitempty"`
	MaxFreqKHz   int   `json:"max_freq_khz,omitempty"`
	Siblings     []int `json:"siblings"`
	L3Shared     []int `json:"l3_shared,omitempty"`
	IsPCore      bool  `json:"is_p_core"`
	IsPrimarySMT bool  `json:"is_primary_smt"`
}

// Topology describes the discovered CPU layout and derived semantic masks.
type Topology struct {
	CPUs            []CPUInfo `json:"cpus"`
	All             []int     `json:"all"`
	PCoresAll       []int     `json:"p_cores_all"`
	PCoresPhys      []int     `json:"p_cores_phys"`
	ECores          []int     `json:"e_cores,omitempty"`
	L3Domains       [][]int   `json:"l3_domains,omitempty"`
	Hybrid          bool      `json:"hybrid"`
	DetectionMethod string    `json:"detection_method"`
}

// Discover reads the live system CPU topology from /sys.
func Discover() (*Topology, error) {
	return DiscoverFrom("/sys")
}

// DiscoverFrom reads CPU topology from an arbitrary sysfs root (useful for testing).
func DiscoverFrom(sysfsRoot string) (*Topology, error) {
	cpuRoot := filepath.Join(sysfsRoot, "devices", "system", "cpu")

	onlineCPUs, err := readOnlineCPUs(cpuRoot)
	if err != nil {
		return nil, fmt.Errorf("topology: discover online CPUs: %w", err)
	}
	if len(onlineCPUs) == 0 {
		return nil, fmt.Errorf("topology: no online CPUs found in %s", cpuRoot)
	}

	onlineSet := make(map[int]struct{}, len(onlineCPUs))
	for _, id := range onlineCPUs {
		onlineSet[id] = struct{}{}
	}

	cpus := make([]CPUInfo, 0, len(onlineCPUs))
	l3Seen := make(map[string]struct{})
	var l3Domains [][]int

	for _, id := range onlineCPUs {
		cpuDir := filepath.Join(cpuRoot, fmt.Sprintf("cpu%d", id))
		info := CPUInfo{
			ID:        id,
			CoreID:    readIntOr(filepath.Join(cpuDir, "topology", "core_id"), -1),
			PackageID: readIntOr(filepath.Join(cpuDir, "topology", "physical_package_id"), 0),
			Capacity:  readIntOr(filepath.Join(cpuDir, "cpu_capacity"), 0),
			MaxFreqKHz: readIntOr(
				filepath.Join(cpuDir, "cpufreq", "cpuinfo_max_freq"),
				0,
			),
		}

		siblings := readCPUListFile(filepath.Join(cpuDir, "topology", "thread_siblings_list"))
		if len(siblings) == 0 {
			siblings = readCPUListFile(filepath.Join(cpuDir, "topology", "core_cpus_list"))
		}
		siblings = filterBySet(siblings, onlineSet)
		if len(siblings) == 0 {
			siblings = []int{id}
		}
		info.Siblings = siblings
		info.IsPrimarySMT = siblings[0] == id

		if l3 := filterBySet(
			readCPUListFile(filepath.Join(cpuDir, "cache", "index3", "shared_cpu_list")),
			onlineSet,
		); len(l3) > 0 {
			info.L3Shared = l3
			key := FormatCPUList(l3)
			if _, ok := l3Seen[key]; !ok {
				l3Seen[key] = struct{}{}
				l3Domains = append(l3Domains, l3)
			}
		}

		cpus = append(cpus, info)
	}

	method := classifyHybrid(sysfsRoot, cpus, onlineSet)

	topo := &Topology{
		CPUs:            cpus,
		All:             slices.Clone(onlineCPUs),
		L3Domains:       l3Domains,
		DetectionMethod: method,
	}

	for _, c := range cpus {
		if c.IsPCore {
			topo.PCoresAll = append(topo.PCoresAll, c.ID)
			if c.IsPrimarySMT {
				topo.PCoresPhys = append(topo.PCoresPhys, c.ID)
			}
		} else {
			topo.ECores = append(topo.ECores, c.ID)
		}
	}

	// Safety fallbacks if classification yields empty sets.
	if len(topo.PCoresAll) == 0 {
		topo.PCoresAll = slices.Clone(topo.All)
	}
	if len(topo.PCoresPhys) == 0 {
		topo.PCoresPhys = slices.Clone(topo.PCoresAll)
	}
	topo.Hybrid = len(topo.ECores) > 0 && len(topo.PCoresAll) > 0

	return topo, nil
}

// Resolve maps a semantic Role to a sorted slice of logical CPU IDs along with
// any non-fatal warnings (e.g. homogeneous fallback or single-CPU scx_lavd note).
func (t *Topology) Resolve(role Role) ([]int, []string, error) {
	if t == nil || len(t.All) == 0 {
		return nil, nil, fmt.Errorf("topology: empty topology")
	}

	var result []int
	var warnings []string

	switch role {
	case "", RoleAll:
		result = slices.Clone(t.All)
	case RolePCoresAll:
		result = slices.Clone(t.PCoresAll)
	case RolePCoresPhys:
		result = slices.Clone(t.PCoresPhys)
	case RoleECores:
		if len(t.ECores) > 0 {
			result = slices.Clone(t.ECores)
		} else {
			result = slices.Clone(t.All)
			warnings = append(warnings, "no E-cores detected on this CPU; falling back to all CPUs")
		}
	default:
		return nil, nil, fmt.Errorf("topology: unknown affinity role %q", role)
	}

	if len(result) == 1 && len(t.All) > 1 {
		warnings = append(warnings,
			fmt.Sprintf("role %q resolves to a single CPU (%d); avoid 1-CPU masks under scx_lavd (--pinned-slice-us)", role, result[0]),
		)
	}

	return result, warnings, nil
}

func classifyHybrid(sysfsRoot string, cpus []CPUInfo, onlineSet map[int]struct{}) string {
	// Tier 1: Intel hybrid PMU topology (/sys/devices/cpu_core/cpus + cpu_atom/cpus).
	pList := filterBySet(readCPUListFile(filepath.Join(sysfsRoot, "devices", "cpu_core", "cpus")), onlineSet)
	eList := filterBySet(readCPUListFile(filepath.Join(sysfsRoot, "devices", "cpu_atom", "cpus")), onlineSet)
	if len(pList) > 0 && len(eList) > 0 {
		pSet := toSet(pList)
		eSet := toSet(eList)
		matched := 0
		for _, c := range cpus {
			_, inP := pSet[c.ID]
			_, inE := eSet[c.ID]
			if inP != inE {
				matched++
			}
		}
		if matched == len(cpus) {
			for i := range cpus {
				_, cpus[i].IsPCore = pSet[cpus[i].ID]
			}
			return "intel_pmu"
		}
	}

	// Tier 2: Asymmetric cpu_capacity (ARM big.LITTLE and kernels exposing capacity tiers).
	minCap, maxCap := 0, 0
	capCount := 0
	for _, c := range cpus {
		if c.Capacity <= 0 {
			continue
		}
		if capCount == 0 || c.Capacity < minCap {
			minCap = c.Capacity
		}
		if c.Capacity > maxCap {
			maxCap = c.Capacity
		}
		capCount++
	}
	if capCount == len(cpus) && maxCap > minCap {
		for i := range cpus {
			cpus[i].IsPCore = cpus[i].Capacity > minCap
		}
		return "cpu_capacity"
	}

	// Tier 3: SMT asymmetry or significant max frequency gap (>= 15%).
	hasMultiSMT, hasSingleSMT := false, false
	minFreq, maxFreq := 0, 0
	freqCount := 0
	for _, c := range cpus {
		if len(c.Siblings) > 1 {
			hasMultiSMT = true
		} else {
			hasSingleSMT = true
		}
		if c.MaxFreqKHz > 0 {
			if freqCount == 0 || c.MaxFreqKHz < minFreq {
				minFreq = c.MaxFreqKHz
			}
			if c.MaxFreqKHz > maxFreq {
				maxFreq = c.MaxFreqKHz
			}
			freqCount++
		}
	}

	if hasMultiSMT && hasSingleSMT {
		for i := range cpus {
			cpus[i].IsPCore = len(cpus[i].Siblings) > 1
		}
		return "smt_asymmetry"
	}

	if freqCount == len(cpus) && maxFreq > minFreq && float64(maxFreq-minFreq)/float64(maxFreq) >= 0.15 {
		for i := range cpus {
			cpus[i].IsPCore = cpus[i].MaxFreqKHz > minFreq
		}
		return "max_freq"
	}

	// Tier 4: Homogeneous CPU (all cores treated as P-cores).
	for i := range cpus {
		cpus[i].IsPCore = true
	}
	return "homogeneous"
}

func readOnlineCPUs(cpuRoot string) ([]int, error) {
	if online := readCPUListFile(filepath.Join(cpuRoot, "online")); len(online) > 0 {
		return online, nil
	}

	entries, err := os.ReadDir(cpuRoot)
	if err != nil {
		return nil, err
	}
	var ids []int
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "cpu") {
			continue
		}
		id, err := strconv.Atoi(strings.TrimPrefix(name, "cpu"))
		if err != nil || id < 0 {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// ParseCPUList parses a Linux sysfs CPU list string (e.g. "0-3,6,8-11")
// into a sorted, deduplicated slice of CPU IDs.
func ParseCPUList(raw string) ([]int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}

	var out []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if startStr, endStr, ok := strings.Cut(part, "-"); ok {
			start, err := strconv.Atoi(strings.TrimSpace(startStr))
			if err != nil || start < 0 {
				return nil, fmt.Errorf("invalid CPU range start in %q", part)
			}
			end, err := strconv.Atoi(strings.TrimSpace(endStr))
			if err != nil || end < start {
				return nil, fmt.Errorf("invalid CPU range end in %q", part)
			}
			for id := start; id <= end; id++ {
				out = append(out, id)
			}
		} else {
			id, err := strconv.Atoi(part)
			if err != nil || id < 0 {
				return nil, fmt.Errorf("invalid CPU id %q", part)
			}
			out = append(out, id)
		}
	}

	slices.Sort(out)
	return slices.Compact(out), nil
}

// FormatCPUList formats a slice of CPU IDs into compact Linux list notation (e.g. "0-3,8-11").
func FormatCPUList(cpus []int) string {
	if len(cpus) == 0 {
		return ""
	}
	sorted := slices.Clone(cpus)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	var parts []string
	start := sorted[0]
	prev := sorted[0]

	flush := func(s, e int) {
		if s == e {
			parts = append(parts, strconv.Itoa(s))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", s, e))
		}
	}

	for _, id := range sorted[1:] {
		if id == prev+1 {
			prev = id
			continue
		}
		flush(start, prev)
		start = id
		prev = id
	}
	flush(start, prev)

	return strings.Join(parts, ",")
}

func readCPUListFile(path string) []int {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	list, err := ParseCPUList(string(data))
	if err != nil {
		return nil
	}
	return list
}

func readIntOr(path string, fallback int) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return fallback
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return fallback
	}
	return v
}

func filterBySet(in []int, allowed map[int]struct{}) []int {
	var out []int
	for _, id := range in {
		if _, ok := allowed[id]; ok {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func toSet(in []int) map[int]struct{} {
	m := make(map[int]struct{}, len(in))
	for _, v := range in {
		m[v] = struct{}{}
	}
	return m
}
