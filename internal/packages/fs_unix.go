//go:build !windows

package packages

// junction always returns false on POSIX systems.
func junction(string) bool { return false }

// AliasPresent always returns false on POSIX systems, which have no app execution aliases.
func AliasPresent(string) bool { return false }
