//go:build !windows

package server

import (
	"errors"
	"io/fs"
	"os"
)

// renamePortable moves path to destination without replacing an existing name where no atomic no-replace rename exists. A file is
// linked under the new name, which fails when the name is taken, then unlinked under the old one; a folder, which cannot be linked,
// is renamed after checking the name is free.
func renamePortable(path, destination string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return hostCode(err)
	}
	if !info.IsDir() {
		if err := os.Link(path, destination); err == nil {
			return hostCode(os.Remove(path))
		} else if errors.Is(err, fs.ErrExist) {
			return failure(codeTaken, "")
		}
	}
	if _, err := os.Lstat(destination); err == nil {
		return failure(codeTaken, "")
	}
	return hostCode(os.Rename(path, destination))
}
