//go:build !windows

package install

// The Apps and Features entries of Windows, which no other system has
func wingetEntry(string) (string, string, bool, bool) { return "", "", false, false }
