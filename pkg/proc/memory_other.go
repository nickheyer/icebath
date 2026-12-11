//go:build !linux && !darwin && !windows && !freebsd && !dragonfly

package proc

// ReadMemory is unsupported on this platform.
func ReadMemory() (Memory, bool) {
	return Memory{Swap: -1}, false
}
