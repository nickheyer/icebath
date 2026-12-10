//go:build !windows

package packages

// junction always returns false on POSIX systems.
func junction(string) bool { return false }
