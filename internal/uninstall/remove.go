package uninstall

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// removePath removes the file or folder and everything in it, and a missing path is not a failure. A link at the path is removed itself,
// never what it points to. When a folder's removal is refused, its folders get owner rights once before the removal is tried again.
func removePath(path string) error {
	if err := guarded(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return fsx.Retry(func() error { return gone(os.Remove(path)) })
	}
	if err := os.RemoveAll(path); err == nil || !errors.Is(err, fs.ErrPermission) {
		return err
	}
	filepath.WalkDir(path, func(at string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			os.Chmod(at, 0o700)
		}
		return nil
	})
	return fsx.Retry(func() error { return os.RemoveAll(path) })
}

// guarded refuses a removal that no uninstall makes, regardless of the item that lists the path: a relative path, a disk root, or the
// user's home folder or a folder that contains it.
func guarded(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s was not removed because it is not an absolute path.", path)
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) == clean {
		return fmt.Errorf("%s was not removed because it is a disk root.", clean)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && (fsx.Within(home, clean) || fsx.Within(fsx.Resolved(home), fsx.Resolved(clean))) {
		return fmt.Errorf("%s was not removed because it is your home folder or contains it.", clean)
	}
	return nil
}

// gone returns the removal's error, or nil when the path was already missing.
func gone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// held reports whether the removal failed because a running program keeps the path open. Only Windows refuses that, and the path can be
// removed after that program exits.
func held(err error) bool {
	return runtime.GOOS == "windows" && fsx.Held(err)
}

// ours reports whether the folder's name marks it as belonging to icebath.
func ours(name string) bool {
	return strings.Contains(strings.ToLower(name), "icebath")
}

// above returns the folders above the path that an uninstall removes when they are empty, nearest first: each folder up to and including
// the nearest one named for icebath. It returns nothing when no folder above the path is named for icebath.
func above(path string) []string {
	var out []string
	for dir := filepath.Dir(filepath.Clean(path)); ; dir = filepath.Dir(dir) {
		if filepath.Dir(dir) == dir {
			return nil
		}
		out = append(out, dir)
		if ours(filepath.Base(dir)) {
			return out
		}
	}
}

// prune removes the folders above the path while they are empty, up to the nearest one named for icebath. It returns the folders it could
// not remove because a running program keeps them open, nearest first.
func prune(path string) []string {
	parents := above(path)
	for i, dir := range parents {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			return nil
		}
		if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if held(err) {
				return parents[i:]
			}
			return nil
		}
	}
	return nil
}
