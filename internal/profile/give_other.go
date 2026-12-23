//go:build unix && !linux

package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/lotekrelay/icebath/v2/internal/launch"
)

// give transfers ownership of dir and its descendants to uid/gid (-1 leaves an ID unchanged), skipping symlinks, other filesystems, and foreign hardlinks.
func give(dir string, uid, gid int, lease *launch.Startup) (int, string, error) {
	top, err := os.Lstat(dir)
	if err != nil {
		return 0, "", err
	}
	if top.Mode()&fs.ModeSymlink != 0 || !top.IsDir() {
		return 0, "", fmt.Errorf("%s is not a standalone directory, so its contents keep their current owner.", dir)
	}
	device := deviceOf(top)
	changed, visited := 0, 0
	var left []string
	lease.Lease(handLease, ownerPhase)
	walk := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if visited++; visited%handRenew == 0 {
			lease.Lease(handLease, ownerPhase)
		}
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				left = append(left, path+": "+err.Error())
			}
			return nil
		}
		info, err := os.Lstat(path)
		if err != nil {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		switch {
		case !ok || info.Mode()&fs.ModeSymlink != 0:
			return nil
		case deviceOf(info) != device:
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		owner := int(st.Uid)
		if uid >= 0 && owner == uid || uid < 0 && int(st.Gid) == gid {
			return nil
		}
		if !info.IsDir() && uint64(st.Nlink) > 1 {
			left = append(left, path+": has "+strconv.FormatUint(uint64(st.Nlink), 10)+" hardlinks owned by UID "+
				strconv.Itoa(owner)+", which may reference a file outside the directory")
			return nil
		}
		if err := os.Lchown(path, uid, gid); err != nil {
			left = append(left, path+": "+err.Error())
			return nil
		}
		changed++
		return nil
	})
	if walk != nil {
		return changed, "", walk
	}
	if len(left) == 0 {
		return changed, "", nil
	}
	return changed, strconv.Itoa(len(left)) + " entries were not changed: " + strings.Join(left, ", ") + ".", nil
}

// deviceOf returns the filesystem device ID for info, or 0 if unavailable.
func deviceOf(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}
