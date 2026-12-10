//go:build !windows

package profile

import (
	"context"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"
)

// OwnerOf returns the owning UID for path (following symlinks), or false if unavailable.
func OwnerOf(path string) (int, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(stat.Uid), true
}

// ownerIDs returns the UID and GID of path without following symlinks, or false if unavailable.
func ownerIDs(path string) (int, int, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return int(stat.Uid), int(stat.Gid), true
}

// Foreign counts entries under dir not owned by uid (without following symlinks) up to most, returning the count and first matching path.
func Foreign(ctx context.Context, dir string, uid, most int) (int, string) {
	found, first := 0, ""
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil || found >= most {
			return filepath.SkipAll
		}
		if err != nil {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
			if found == 0 {
				first = path
			}
			found++
		}
		return nil
	})
	return found, first
}

// room returns the available bytes for unprivileged users on the filesystem containing dir, or -1 if unavailable.
func room(dir string) int64 {
	var stat syscall.Statfs_t
	if syscall.Statfs(dir, &stat) != nil || stat.Blocks == 0 {
		return -1
	}
	free := uint64(stat.Bavail) * uint64(stat.Bsize)
	return int64(min(free, math.MaxInt64))
}
