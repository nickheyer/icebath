//go:build darwin

package proc

import "golang.org/x/sys/unix"

// Memory of this computer as the kernel counts it: all of it, and the pages it hands to new work, those free and those holding what it
// lets go of as work needs them, speculative, purgeable and backed by files. false where it can't be read
func ReadMemory() (Memory, bool) {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil || total == 0 {
		return Memory{}, false
	}
	free, err := unix.SysctlUint32("vm.page_free_count")
	if err != nil {
		return Memory{}, false
	}
	pages := int64(free)
	// A count this version of the system does not keep is passed over
	for _, name := range []string{"vm.page_speculative_count", "vm.page_purgeable_count", "vm.page_pageable_external_count"} {
		if count, err := unix.SysctlUint32(name); err == nil {
			pages += int64(count)
		}
	}
	return Memory{Total: int64(total), Available: min(pages*int64(unix.Getpagesize()), int64(total))}, true
}
