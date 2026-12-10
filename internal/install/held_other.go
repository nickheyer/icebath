//go:build !windows

package install

// wingetEntry is a stub on non-Windows platforms.
func wingetEntry(string) (string, string, bool, bool) { return "", "", false, false }
