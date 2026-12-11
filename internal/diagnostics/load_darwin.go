//go:build darwin

package diagnostics

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

// loadavg returns the one-minute load average from the vm.loadavg sysctl, or nil when unreadable. struct loadavg holds three 32-bit
// fixed-point averages, then the 64-bit scale they are divided by, aligned to 8 bytes.
func loadavg() *float64 {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil || len(raw) < 24 {
		return nil
	}
	scale := binary.NativeEndian.Uint64(raw[16:24])
	if scale == 0 {
		return nil
	}
	n := float64(binary.NativeEndian.Uint32(raw[0:4])) / float64(scale)
	return &n
}
