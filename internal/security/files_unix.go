//go:build !windows

package security

import (
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// What others may do with the file or folder by the bits of its mode: those of every user, and those of its group unless the group is the
// owner's own, as a system that gives each user a group of their own makes it
func others(path string, info os.FileInfo) (Reach, error) {
	mode := info.Mode().Perm()
	read, write := os.FileMode(0o004), os.FileMode(0o002)
	if info.IsDir() {
		read |= 0o001
	}
	reach := Reach{Read: mode&read != 0, Write: mode&write != 0}
	if reach.Open() {
		reach.Who = "every user of this computer"
	}
	if group, ok := shared(info); ok {
		groupRead, groupWrite := mode&(read<<3) != 0, mode&(write<<3) != 0
		if (groupRead || groupWrite) && !reach.Open() {
			reach.Who = "the users of the group " + group
		}
		reach.Read, reach.Write = reach.Read || groupRead, reach.Write || groupWrite
	}
	return reach, nil
}

// Name of the group of the file when others are in it: false for the owner's own group, named as the owner is with no other member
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

// Takes every permission of the group and of others off the file or folder, the owner keeping reading and changing it
func private(path string, dir bool) error {
	if dir {
		return os.Chmod(path, 0o700)
	}
	return os.Chmod(path, 0o600)
}

// Takes the write bits of the group and of others off the file or folder, what they may read or run of it left as it is
func unwritable(path string, info os.FileInfo) error {
	return os.Chmod(path, info.Mode().Perm()&^0o022|info.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky))
}

// Whether the user icebath runs as owns the file or folder
func owned(path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}

// Whether others may change the entries of the folder: it is writable by others, and not one whose entries only their owners may remove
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
