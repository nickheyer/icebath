//go:build !linux && !darwin

package server

// Files this process may hold open: no bound the system sets for a process here, such as on Windows, whose handles have none to raise
func openFiles() (int64, int64) {
	return -1, -1
}

// Raises nothing, as nothing bounds the files here
func raiseFiles(int64) (int64, int64, string) {
	return -1, -1, ""
}
