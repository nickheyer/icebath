//go:build !windows

package places

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// others reports who besides the owner can write to path based on its mode and ownership
// (world-writable, shared writable group, or owned by a non-root user other than the current euid).
func others(_ string, info os.FileInfo) (string, error) {
	mode := info.Mode().Perm()
	if mode&0o002 != 0 {
		return "any user on this computer", nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil
	}
	if mode&0o020 != 0 {
		if group, shared := groupOf(stat); shared {
			return "members of group " + group, nil
		}
	}
	if uid := int(stat.Uid); uid != os.Geteuid() && uid != 0 {
		name := strconv.Itoa(uid)
		if owner, err := user.LookupId(name); err == nil {
			name = owner.Username
		}
		return "user " + name, nil
	}
	return "", nil
}

// groupOf returns the file's group name and whether it is a shared group rather than the owner's personal group.
func groupOf(stat *syscall.Stat_t) (string, bool) {
	gid := strconv.FormatUint(uint64(stat.Gid), 10)
	name := gid
	if group, err := user.LookupGroupId(gid); err == nil {
		name = group.Name
	}
	if owner, err := user.LookupId(strconv.FormatUint(uint64(stat.Uid), 10)); err == nil && owner.Username == name && owner.Gid == gid {
		return name, false
	}
	return name, true
}

// Identity returns a stable device:inode identifier for path regardless of symlinks or renames.
func Identity(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("cannot read file info for %s", path)
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
