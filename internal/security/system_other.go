//go:build !linux

package security

// mounted always returns true on non-Linux hosts where ephemeral container filesystems do not apply.
func mounted(string) bool {
	return true
}
