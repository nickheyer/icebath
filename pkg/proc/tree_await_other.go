//go:build !linux && !windows

package proc

// awaitExit returns false on platforms without WNOWAIT waitid support.
func awaitExit(int) bool { return false }
