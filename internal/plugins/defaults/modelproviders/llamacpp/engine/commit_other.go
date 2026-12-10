//go:build !windows

package engine

// commitRoom returns remaining system commit headroom on platforms that enforce commit limits.
func commitRoom() (int64, bool) {
	return 0, false
}
