//go:build linux

package enforcer

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

// schedParam mirrors struct sched_param in <linux/sched/types.h>.
type schedParam struct {
	Priority int32
}

// LinuxSyscalls executes real Linux scheduling and affinity syscalls per TID.
type LinuxSyscalls struct{}

// NewLinuxSyscalls returns the production Linux SyscallOps implementation.
func NewLinuxSyscalls() *LinuxSyscalls {
	return &LinuxSyscalls{}
}

// SetScheduler invokes sched_setscheduler(tid, policy, &sched_param{priority}).
func (LinuxSyscalls) SetScheduler(tid int, policy uint32, priority int) error {
	param := schedParam{Priority: int32(priority)}
	_, _, errno := unix.Syscall(
		unix.SYS_SCHED_SETSCHEDULER,
		uintptr(tid),
		uintptr(policy),
		uintptr(unsafe.Pointer(&param)),
	)
	if errno != 0 {
		return fmt.Errorf("sched_setscheduler(tid=%d, policy=%#x, prio=%d): %w", tid, policy, priority, errno)
	}
	return nil
}

// SetPriority invokes setpriority(PRIO_PROCESS, tid, nice).
// On Linux, PRIO_PROCESS with a thread ID modifies that exact thread's nice value.
func (LinuxSyscalls) SetPriority(tid int, nice int) error {
	if err := unix.Setpriority(unix.PRIO_PROCESS, tid, nice); err != nil {
		return fmt.Errorf("setpriority(tid=%d, nice=%d): %w", tid, nice, err)
	}
	return nil
}

// GetAffinity invokes sched_getaffinity(tid) and returns the sorted slice of allowed CPUs.
func (LinuxSyscalls) GetAffinity(tid int) ([]int, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(tid, &set); err != nil {
		return nil, fmt.Errorf("sched_getaffinity(tid=%d): %w", tid, err)
	}
	cpus := make([]int, 0, set.Count())
	// unix.CPUSet supports up to 1024 CPUs (16 * 64-bit words).
	for cpu := 0; cpu < 1024; cpu++ {
		if set.IsSet(cpu) {
			cpus = append(cpus, cpu)
		}
	}
	return cpus, nil
}

// SetAffinity invokes sched_setaffinity(tid, mask) for the given list of CPUs.
func (LinuxSyscalls) SetAffinity(tid int, cpus []int) error {
	var set unix.CPUSet
	for _, cpu := range cpus {
		if cpu < 0 || cpu >= 1024 {
			return fmt.Errorf("sched_setaffinity(tid=%d): cpu %d out of supported range [0..1023]", tid, cpu)
		}
		set.Set(cpu)
	}
	if err := unix.SchedSetaffinity(tid, &set); err != nil {
		return fmt.Errorf("sched_setaffinity(tid=%d, cpus=%v): %w", tid, cpus, err)
	}
	return nil
}
