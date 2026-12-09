//go:build !windows

package sqlitex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
)

// owners returns the owner that the user's own files have: the effective user id for this process, written in decimal
func owners() []string {
	return []string{strconv.Itoa(os.Geteuid())}
}

// ownerAt returns the user id, written in decimal, that owns the link at path when link is true, and the file that the path leads to
// otherwise. It returns an empty string when that entry is missing or the system does not report an owner
func ownerAt(path string, link bool) string {
	stat := os.Stat
	if link {
		stat = os.Lstat
	}
	info, err := stat(path)
	if err != nil {
		return ""
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return strconv.FormatUint(uint64(st.Uid), 10)
	}
	return ""
}

// chmodPinned refuses a link at path, does nothing to a path that is not a regular file, and changes the mode on a regular file through
// chmodNoFollow
func chmodPinned(path string, mode fs.FileMode) error {
	if regular, err := pinnable(path); !regular || err != nil {
		return err
	}
	return chmodNoFollow(path, mode)
}

// chmodNoFollow changes the mode with a chmod that never follows the last link in the path: fchmodat2 on Linux 6.6 and later, and
// fchmodat with AT_SYMLINK_NOFOLLOW on macOS and the BSDs. On older Linux kernels the call answers EOPNOTSUPP, and chmodRooted makes the
// change instead. A link that appeared at path after the check in chmodPinned returns a *Planted error, and its target keeps its mode
func chmodNoFollow(path string, mode fs.FileMode) error {
	err := unix.Fchmodat(unix.AT_FDCWD, path, modeBits(mode), unix.AT_SYMLINK_NOFOLLOW)
	switch {
	case errors.Is(err, unix.EOPNOTSUPP):
		if err := chmodRooted(path, mode); err != nil {
			return err
		}
	case err != nil:
		return &fs.PathError{Op: "chmod", Path: path, Err: err}
	}
	return swapped(path)
}

// chmodRooted checks the path again and changes the mode through os.Root. On a Linux kernel without fchmodat2, os.Root reaches the file
// through an O_PATH descriptor and /proc/self/fd the way the C library does. A descriptor opened with O_PATH has no locks, so closing it
// keeps every SQLite lock in place. os.Root answers EOPNOTSUPP in two cases. A link swapped in after the check is one, and chmodNoFollow
// refuses that link through swapped. The other case is a system without /proc mounted, and the mode then stays unchanged, because a chmod
// by path could follow a link swapped in at any moment
func chmodRooted(path string, mode fs.FileMode) error {
	if regular, err := pinnable(path); !regular || err != nil {
		return err
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	err = root.Chmod(filepath.Base(path), mode)
	var failed *fs.PathError
	switch {
	case errors.Is(err, unix.EOPNOTSUPP):
		return nil
	case errors.As(err, &failed):
		return &fs.PathError{Op: "chmod", Path: path, Err: failed.Err}
	}
	return err
}

// pinnable reports whether path is a regular file. It returns a *Planted error when path is a symbolic link
func pinnable(path string) (bool, error) {
	info, err := os.Lstat(path)
	switch {
	case err != nil:
		return false, err
	case info.Mode()&fs.ModeSymlink != 0:
		return false, &Planted{Path: path}
	}
	return info.Mode().IsRegular(), nil
}

// swapped returns a *Planted error when a symbolic link replaced the file at path while its mode changed. macOS and the BSDs then change
// the link's own mode, and its target keeps its mode
func swapped(path string) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return &Planted{Path: path}
	}
	return nil
}

// modeBits returns the permission, setuid, setgid and sticky bits of mode in the form that chmod takes
func modeBits(mode fs.FileMode) uint32 {
	bits := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= unix.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= unix.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		bits |= unix.S_ISVTX
	}
	return bits
}
