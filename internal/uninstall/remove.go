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

// Removes the file or folder whole, nothing there being no failure: a link at the path goes itself and never what it leads to, and a
// folder whose removal is refused is given its owner's rights once before it is tried again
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

// Refusal of a removal no uninstall makes whatever names the path: a relative path, the root of a file system, or the user's home folder
// or a folder holding it
func guarded(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s is no whole path, so it was left as it is.", path)
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) == clean {
		return fmt.Errorf("%s is the root of a disk, so it was left as it is.", clean)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && (fsx.Within(home, clean) || fsx.Within(fsx.Resolved(home), fsx.Resolved(clean))) {
		return fmt.Errorf("%s holds your home folder, so it was left as it is.", clean)
	}
	return nil
}

// Failure of a removal, none for what is gone already
func gone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Whether a failure to remove is a running program holding the path open, as Windows refuses, which goes once that program ended
func held(err error) bool {
	return runtime.GOOS == "windows" && fsx.Held(err)
}

// Whether a name says the folder is icebath's
func ours(name string) bool {
	return strings.Contains(strings.ToLower(name), "icebath")
}

// Folders above the path that an uninstall removes once they are empty: those up to the nearest one named for icebath, which goes too,
// nearest first; none when no folder above it is named for icebath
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

// Removes the folders above the path while they are empty, up to the nearest one named for icebath: those it could not remove because
// something still holds them, nearest first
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
