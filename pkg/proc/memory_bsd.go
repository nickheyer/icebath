//go:build freebsd || dragonfly

package proc

import "golang.org/x/sys/unix"

// ReadMemory reads total and available physical memory (free plus inactive pages) via sysctl.
func ReadMemory() (Memory, bool) {
	total, err := unix.SysctlUint64("hw.physmem")
	if err != nil {
		// 32-bit kernels expose hw.physmem as a 32-bit uint.
		small, err := unix.SysctlUint32("hw.physmem")
		if err != nil {
			return Memory{}, false
		}
		total = uint64(small)
	}
	free, err := unix.SysctlUint32("vm.stats.vm.v_free_count")
	if err != nil || total == 0 {
		return Memory{}, false
	}
	pages := int64(free)
	if inactive, err := unix.SysctlUint32("vm.stats.vm.v_inactive_count"); err == nil {
		pages += int64(inactive)
	}
	// No cheap swap counter exists here.
	return Memory{Total: int64(total), Available: min(pages*int64(unix.Getpagesize()), int64(total)), Swap: -1}, true
}
