//go:build darwin

package proc

import "golang.org/x/sys/unix"

// ReadMemory reads total and available memory (free, speculative, purgeable, and external pages) via sysctl.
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
	// Skip optional VM page counters unsupported on this macOS version.
	for _, name := range []string{"vm.page_speculative_count", "vm.page_purgeable_count", "vm.page_pageable_external_count"} {
		if count, err := unix.SysctlUint32(name); err == nil {
			pages += int64(count)
		}
	}
	return Memory{Total: int64(total), Available: min(pages*int64(unix.Getpagesize()), int64(total))}, true
}
