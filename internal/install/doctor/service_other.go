//go:build !windows

package doctor

// restartsOnFailure is a stub on non-Windows platforms where install.Service is unused.
func restartsOnFailure(string) (bool, error) {
	return false, nil
}
