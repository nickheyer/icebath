//go:build !linux && !windows

package git

// workingIn reports whether a git process may work in places. Without a way to read where another process works, every running
// git counts as working here, so a lock stays while any git runs.
func workingIn([]string) (bool, bool) {
	return Running(), true
}
