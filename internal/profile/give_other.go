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

	"github.com/nickheyer/icebath/v2/internal/launch"
)

// give transfers the folder and everything below it that the owner does not own to the ids, and -1 leaves an id unchanged. A link is never
// followed or changed, another file system is never entered, and a file with several names that the owner does not own is skipped,
// because it may be another name for a file outside the folder. The walk holds a progress lease on the startup watchdog given, nil for
// none, renewed every handRenew entries it visits. It returns how many entries changed owner and, for the user, every entry that did not.
func give(dir string, uid, gid int, lease *launch.Startup) (int, string, error) {
	top, err := os.Lstat(dir)
	if err != nil {
		return 0, "", err
	}
	if top.Mode()&fs.ModeSymlink != 0 || !top.IsDir() {
		return 0, "", fmt.Errorf("%s is not a separate folder, so its contents keep their owner.", dir)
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
			left = append(left, path+": it has "+strconv.FormatUint(uint64(st.Nlink), 10)+" names and belongs to the user "+
				strconv.Itoa(owner)+", so it may be a file outside the folder under another name")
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

// Device of the file system an entry is on, zero when it can't be told
func deviceOf(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}
