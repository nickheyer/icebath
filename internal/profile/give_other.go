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
)

// Most of what a hand-over left that it names; the count says the rest
const leftNamed = 10

// Gives the folder and everything below it that is not the owner's to the ids, -1 leaving an id: a link is never followed nor changed,
// another file system never entered, and a file with more names than one that is not the owner's is left, as it may be another name of a
// file outside the folder. How many entries changed hands, and what was left, a line a person reads
func give(dir string, uid, gid int) (int, string, error) {
	top, err := os.Lstat(dir)
	if err != nil {
		return 0, "", err
	}
	if top.Mode()&fs.ModeSymlink != 0 || !top.IsDir() {
		return 0, "", fmt.Errorf("%s is no folder of its own, so nothing in it is given away.", dir)
	}
	device := deviceOf(top)
	changed := 0
	var left []string
	walk := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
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
	named := left[:min(len(left), leftNamed)]
	line := strconv.Itoa(len(left)) + " entries were left as they are: " + strings.Join(named, "; ")
	if len(left) > leftNamed {
		line += "; and " + strconv.Itoa(len(left)-leftNamed) + " more"
	}
	return changed, line + ".", nil
}

// Device of the file system an entry is on, zero when it can't be told
func deviceOf(info fs.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}
