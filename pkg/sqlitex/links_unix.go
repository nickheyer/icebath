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

// owners returns the effective UID of this process in decimal string form.
func owners() []string {
	return []string{strconv.Itoa(os.Geteuid())}
}

// ownerAt returns the decimal UID owning path (using Lstat if link is true, Stat otherwise), or empty if unavailable.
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

// chmodPinned refuses symlinks, ignores non-regular files, and updates permissions via chmodNoFollow.
func chmodPinned(path string, mode fs.FileMode) error {
	if regular, err := pinnable(path); !regular || err != nil {
		return err
	}
	return chmodNoFollow(path, mode)
}

// chmodNoFollow sets mode without following the final path component, falling back to chmodRooted on EOPNOTSUPP (older Linux kernels).
// Returns *Planted if a symlink is swapped in during the operation.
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

// chmodRooted re-checks path and sets mode via os.Root (O_PATH + /proc/self/fd) on kernels lacking fchmodat2 without closing any locking descriptor.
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

// pinnable reports whether path is a regular file, returning *Planted if path is a symlink.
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

// swapped returns *Planted if path is now a symlink (catching symlink races on macOS/BSD where fchmodat updates the link itself).
func swapped(path string) error {
	if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return &Planted{Path: path}
	}
	return nil
}

// modeBits converts mode into Unix permission, setuid, setgid, and sticky bits.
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
