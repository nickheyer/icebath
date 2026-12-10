//go:build !linux && !darwin

package server

// openFiles returns -1, -1 on platforms without an RLIMIT_NOFILE open-file limit.
func openFiles() (int64, int64) {
	return -1, -1
}

// raiseFiles is a no-op on platforms without an RLIMIT_NOFILE limit.
func raiseFiles(int64) (int64, int64, string) {
	return -1, -1, ""
}
