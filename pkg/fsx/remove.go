package fsx

import (
	"errors"
	"io/fs"
	"os"
)

// RemoveTree removes path and everything below it like os.RemoveAll. When the removal is refused for lack of permission it gives
// every folder in the tree owner read, write and search permission, then removes the tree again: a module or package cache may hold
// folders nobody can write, which os.RemoveAll cannot empty. Read-only files need nothing here, since unix removes them by their
// folder's permission and os.Remove clears the read-only attribute on windows, so a git clone's read-only objects go on the first
// pass. Symbolic links and other reparse points are removed themselves and never followed: a link at path is never opened up, and
// the folders below it are changed through an os.Root of the tree, which refuses any name that leads out of it, even one a link
// swapped in during the walk. No file is changed, so a hard link to a file outside the tree leaves that file as it was.
func RemoveTree(path string) error {
	err := Retry(func() error { return os.RemoveAll(path) })
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	info, lerr := os.Lstat(path)
	if lerr != nil || !info.IsDir() {
		// A link or a file at path is removed itself, so there is no tree below it to open up.
		return err
	}
	if mode := info.Mode().Perm(); mode&0o700 != 0o700 {
		// The tree can only be opened once its top folder lets this account in.
		os.Chmod(path, mode|0o700)
	}
	root, rerr := os.OpenRoot(path)
	if rerr != nil {
		return err
	}
	fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() || name == "." {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		// WalkDir lists a folder after this call returns, so opening it up here lets the walk reach what is inside.
		if mode := info.Mode().Perm(); mode&0o700 != 0o700 {
			root.Chmod(name, mode|0o700)
		}
		return nil
	})
	root.Close()
	return Retry(func() error { return os.RemoveAll(path) })
}
