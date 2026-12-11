//go:build !windows

package git

// unshim returns exe: the Git for Windows launcher shim it replaces exists only on Windows.
func unshim(exe string, _ map[string]string) string { return exe }
