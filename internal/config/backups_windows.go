//go:build windows

package config

// foreign always returns false on Windows because file permissions use ACLs rather than numeric UIDs.
func foreign(string) bool {
	return false
}
