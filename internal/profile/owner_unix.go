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

// User id that owns the path, false when it can't be told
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

// Owner and group ids of the path itself, never what a link at it names. false when they can't be told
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

// How many entries of the folder and below it belong to another user than the uid, at most the count given, and the first of them; links
// are looked at and never followed, and the look ends with the context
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

// Bytes a user may still store on the volume of the folder, negative when the volume tells nothing
func room(dir string) int64 {
	var stat syscall.Statfs_t
	if syscall.Statfs(dir, &stat) != nil || stat.Blocks == 0 {
		return -1
	}
	free := uint64(stat.Bavail) * uint64(stat.Bsize)
	return int64(min(free, math.MaxInt64))
}
