//go:build !linux

package diagnostics

// summary returns the PID alone where /proc is unavailable.
func summary(pid int) Summary {
	return Summary{PID: pid}
}

// tracerOf is unknown outside Linux and returns 0.
func tracerOf(int) int {
	return 0
}

// Alignment is only checked under systemd on Linux and returns false here.
func (d *Diagnostics) Alignment() (Alignment, bool) {
	return Alignment{}, false
}
