//go:build !linux && !darwin && !windows

package fsx

// RenameFresh moves src to dst without replacing an existing entry.
func RenameFresh(src, dst string) error {
	return renamePortable(src, dst)
}
