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

// removePath deletes a file, symlink (without following it), or directory recursively. Missing paths succeed. On permission errors,
// directory permissions are updated to 0700 once before retrying.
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

// guarded rejects unsafe removal targets: relative paths, filesystem roots, and the user's home directory or its ancestors.
func guarded(path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s was not removed because it is not an absolute path.", path)
	}
	clean := filepath.Clean(path)
	if filepath.Dir(clean) == clean {
		return fmt.Errorf("%s was not removed because it is a filesystem root.", clean)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" && (fsx.Within(home, clean) || fsx.Within(fsx.Resolved(home), fsx.Resolved(clean))) {
		return fmt.Errorf("%s was not removed because it is or contains the home directory.", clean)
	}
	return nil
}

// gone returns err unless it indicates the path does not exist.
func gone(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// held reports whether removal failed due to an open file lock on Windows.
func held(err error) bool {
	return runtime.GOOS == "windows" && fsx.Held(err)
}

// ours reports whether a directory name belongs to icebath.
func ours(name string) bool {
	return strings.Contains(strings.ToLower(name), "icebath")
}

// above returns parent directories up to and including the nearest icebath directory, nearest first.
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

// prune removes empty parent directories up to the nearest icebath directory, returning any locked by a running process.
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
