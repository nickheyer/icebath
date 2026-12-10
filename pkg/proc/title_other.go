//go:build !linux && !darwin

package proc

// retitle is unsupported on this platform and returns false.
func retitle(string) bool { return false }
