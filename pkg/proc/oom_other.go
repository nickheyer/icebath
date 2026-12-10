//go:build !linux

package proc

// OOMKills is unsupported on non-Linux platforms.
func OOMKills() (group, host int64, ok bool) {
	return -1, -1, false
}

// OOMGroup is unsupported on non-Linux platforms.
func OOMGroup() (uint64, bool) {
	return 0, false
}
