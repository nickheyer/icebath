//go:build !windows

package places

import (
	"fmt"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// Who other than its owner may change the file or folder, by the bits of its mode and its owner: every user when every user may write it,
// the users of its group when they may and the group is not its owner's own, as a system that gives each user a group of their own makes
// it, and its owner when that is another user than icebath runs as, the system's administrator aside
func others(_ string, info os.FileInfo) (string, error) {
	mode := info.Mode().Perm()
	if mode&0o002 != 0 {
		return "every user of this computer", nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil
	}
	if mode&0o020 != 0 {
		if group, shared := groupOf(stat); shared {
			return "the users of the group " + group, nil
		}
	}
	if uid := int(stat.Uid); uid != os.Geteuid() && uid != 0 {
		name := strconv.Itoa(uid)
		if owner, err := user.LookupId(name); err == nil {
			name = owner.Username
		}
		return "the user " + name, nil
	}
	return "", nil
}

// Name of the group of the file, and whether others are in it: false for the owner's own group, named as the owner is with no other member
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

// What tells the folder from every other one of this computer, whatever it is called: its device and its number on it
func Identity(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("%s tells nothing of what it is", path)
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
