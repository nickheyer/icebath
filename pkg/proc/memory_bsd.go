//go:build freebsd || dragonfly

package proc

import "golang.org/x/sys/unix"

// Memory of this computer as the kernel counts it: all of it, and the pages it hands to new work, those free and those inactive; false
// where it can't be read
func ReadMemory() (Memory, bool) {
	total, err := unix.SysctlUint64("hw.physmem")
	if err != nil {
		// A system of 32 bits keeps it in 4 bytes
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
	return Memory{Total: int64(total), Available: min(pages*int64(unix.Getpagesize()), int64(total))}, true
}
