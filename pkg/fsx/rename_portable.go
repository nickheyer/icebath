//go:build !windows

package fsx

import (
	"errors"
	"io/fs"
	"os"
)

// renamePortable moves src to dst without replacing an existing entry where no atomic no-replace rename exists.
// Non-directory entries are hard-linked under dst and then unlinked at src, while directories are checked and renamed.
func renamePortable(src, dst string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if err := os.Link(src, dst); err == nil {
			if rerr := os.Remove(src); rerr != nil {
				_ = os.Remove(dst)
				return rerr
			}
			return nil
		} else if errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	if _, err := os.Lstat(dst); err == nil {
		return &os.LinkError{Op: "rename", Old: src, New: dst, Err: fs.ErrExist}
	}
	return os.Rename(src, dst)
}
