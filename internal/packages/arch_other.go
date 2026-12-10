//go:build !darwin && !windows

package packages

// emulatedOnArm64 always returns false on platforms other than macOS and Windows.
func emulatedOnArm64() bool { return false }
