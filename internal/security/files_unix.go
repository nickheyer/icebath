//go:build !windows

package security

import (
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// others inspects Unix permission bits for world access and non-personal group access.
func others(path string, info os.FileInfo) (Reach, error) {
	mode := info.Mode().Perm()
	read, write := os.FileMode(0o004), os.FileMode(0o002)
	if info.IsDir() {
		read |= 0o001
	}
	reach := Reach{Read: mode&read != 0, Write: mode&write != 0}
	if reach.Open() {
		reach.Who = "all local users"
	}
	if group, ok := shared(info); ok {
		groupRead, groupWrite := mode&(read<<3) != 0, mode&(write<<3) != 0
		if (groupRead || groupWrite) && !reach.Open() {
			reach.Who = "members of group " + group
		}
		reach.Read, reach.Write = reach.Read || groupRead, reach.Write || groupWrite
	}
	return reach, nil
}

// shared returns the file's group name if it is not the owner's dedicated single-user group.
func shared(info os.FileInfo) (string, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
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

// private restricts permissions to the owner (0700 for directories, 0600 for files).
func private(path string, dir bool) error {
	if dir {
		return os.Chmod(path, 0o700)
	}
	return os.Chmod(path, 0o600)
}

// unwritable clears group and world write bits while preserving read, execute, and special mode bits.
func unwritable(path string, info os.FileInfo) error {
	return os.Chmod(path, info.Mode().Perm()&^0o022|info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
}

// owned reports whether the effective UID owns path.
func owned(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}

// replaceable reports whether non-owners can modify directory entries without sticky-bit protection.
func replaceable(dir string) (bool, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSticky != 0 {
		return false, nil
	}
	reach, err := others(dir, info)
	return reach.Write, err
}
