//go:build windows

package detect

// heldOpen reports false on Windows, where file locks belong to the handle that took them, so reading a file another handle of this
// process holds open cannot drop them.
func heldOpen(string) bool { return false }
