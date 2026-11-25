//go:build !linux && !darwin && !windows && !freebsd && !dragonfly

package proc

// Memory of this computer, which this system does not tell: false
func ReadMemory() (Memory, bool) {
	return Memory{}, false
}
