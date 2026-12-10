//go:build windows

package sessions

// fdRoom always returns true on Windows where RLIMIT_NOFILE does not constrain reader pool expansion.
func fdRoom() bool { return true }
