//go:build !darwin

package git

// systemGit reports whether path is the macOS placeholder git, which exists only on macOS.
func systemGit(string) bool { return false }

// stubbed reports whether executable is the macOS placeholder git, which exists only on macOS.
func stubbed(string, map[string]string) bool { return false }
