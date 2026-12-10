//go:build !windows

package sessions

// retriedRemoval reports whether a failed file removal should be retried after a short wait.
// Unix unlinks open files cleanly, so failures are permanent and never retried.
func retriedRemoval(error) bool { return false }
