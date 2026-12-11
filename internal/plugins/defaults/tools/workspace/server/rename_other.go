//go:build !linux && !darwin && !windows

package server

// renameFresh moves path to destination without replacing an existing name.
func renameFresh(path, destination string) error {
	return renamePortable(path, destination)
}
