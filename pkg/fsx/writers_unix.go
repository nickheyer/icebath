//go:build !windows

package fsx

import (
	"os"
	"os/user"
	"runtime"
	"strconv"
	"syscall"
)

// adminGroup is the group of administrators on macOS, whose members can act as root anyway.
const adminGroup = 80

// Writers reports who besides this account and the system's administrators can change path, following symbolic links: anyone when it
// is world-writable, another account that owns it, or the members of a shared group that may write it. It returns "" when nobody else
// can.
func Writers(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	mode := info.Mode().Perm()
	if mode&0o002 != 0 {
		return "any user on this computer", nil
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil
	}
	if uid := int(stat.Uid); uid != os.Geteuid() && uid != 0 {
		name := strconv.Itoa(uid)
		if owner, err := user.LookupId(name); err == nil {
			name = owner.Username
		}
		return "user " + name, nil
	}
	if mode&0o020 == 0 || stat.Gid == 0 || runtime.GOOS == "darwin" && stat.Gid == adminGroup {
		return "", nil
	}
	gid := strconv.FormatUint(uint64(stat.Gid), 10)
	name := gid
	if group, err := user.LookupGroupId(gid); err == nil {
		name = group.Name
	}
	// A group that is the owner's own personal group adds nobody.
	if owner, err := user.LookupId(strconv.FormatUint(uint64(stat.Uid), 10)); err == nil && owner.Username == name && owner.Gid == gid {
		return "", nil
	}
	return "members of group " + name, nil
}
