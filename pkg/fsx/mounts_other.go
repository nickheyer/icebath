//go:build !linux && !windows && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

// mountKind returns an empty string on platforms without filesystem type detection.
func mountKind(string) string {
	return ""
}
