//go:build !linux && !windows && !darwin && !freebsd && !netbsd && !openbsd && !dragonfly

package fsx

// mountKind returns no kind, since this code asks these systems for none
func mountKind(string) string {
	return ""
}
