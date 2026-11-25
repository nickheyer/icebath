//go:build !windows

package engine

// Bytes the system lets a program commit, which only Windows caps the server by: none
func commitRoom() (int64, bool) {
	return 0, false
}
