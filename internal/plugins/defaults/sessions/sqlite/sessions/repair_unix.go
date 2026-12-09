//go:build !windows

package sessions

// retriedRemoval reports whether a removal that failed with err is worth trying again in a moment. A unix system removes a file that a
// process still has open, so a removal there fails only for a reason that waiting does not clear
func retriedRemoval(error) bool { return false }
