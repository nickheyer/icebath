//go:build !windows

package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// lockMode is the permission of a new lock file: only this account may open it, so another account can neither read its holder nor
// take the lock to stall this one. In a folder shared with its group the lock file becomes sharedMode (tighten).
const lockMode = 0o600

// sharedMode is the permission of a lock file in a folder its group may write, such as a home a package manager shares with a group:
// every account of that group takes the same locks there, and accounts outside it still cannot open them.
const sharedMode = 0o660

// nonBlock opens a file without waiting, so a FIFO planted at a lock path cannot stall a reader.
const nonBlock = unix.O_NONBLOCK

// openLockFile opens or creates a lock file without following symbolic links or blocking on special files.
func openLockFile(path string, flags int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flags|noFollow|nonBlock, perm)
}

// tighten checks the lock file f opened at path before anything is written into it. It refuses a file that is not regular or has other
// hard links, because stamping the holder truncates whatever file sits at the lock path, and a file another account owns unless the
// folder is shared with its group and the file is closed to accounts outside it. It sets this account's own lock file to lockMode, or
// to sharedMode in a shared folder. The checks run on the open descriptor, so the file cannot be swapped in between.
func tighten(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !ok || !info.Mode().IsRegular():
		return &UnsafeLockError{Path: path}
	case st.Nlink > 1:
		return &UnsafeLockError{Path: path, Linked: true}
	}
	shared := sharedFolder(filepath.Dir(path))
	if int(st.Uid) != os.Geteuid() {
		if !shared || info.Mode().Perm()&0o007 != 0 {
			return &UnsafeLockError{Path: path}
		}
		return nil
	}
	want := fs.FileMode(lockMode)
	if shared {
		want = sharedMode
	}
	if info.Mode().Perm() != want {
		// A file system that keeps no mode per file (FAT, some network shares) refuses the change. The file is still this account's
		// own singly linked regular file there, so it stays in use.
		_ = f.Chmod(want)
	}
	return nil
}

// sharedFolder reports whether dir is a folder its group may write, which is how a home is shared between the accounts of one group.
// A sticky folder open to everyone (a temporary folder) is not shared that way.
func sharedFolder(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && info.Mode().Perm()&0o020 != 0 && info.Mode()&fs.ModeSticky == 0
}

// planted reports whether opening a lock file failed because a symbolic link sits at its path, which O_NOFOLLOW refuses.
func planted(err error) bool {
	return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EMLINK)
}

// replaceStale removes the lock file at path, which this account could not use (cause), when it can prove that no process holds it:
// a regular, singly linked file whose recorded holder is not a running process and whose lock it takes through a read-only descriptor.
// The file is removed while that lock is held, so a late locker of the old file never shares a lock with the new one, and every
// winner checks that the path still names the file it locked (stillNames). It reports whether the path is worth opening again. A file
// this account cannot even read, cannot lock through a read-only descriptor (a network file system) or cannot remove is refused with
// the recovery commands, and a file some process holds is reported as held.
func replaceStale(path string, cause error) (bool, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, cause
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !ok || !info.Mode().IsRegular():
		return false, unsafeCause(cause, &UnsafeLockError{Path: path})
	case st.Nlink != 1:
		return false, unsafeCause(cause, &UnsafeLockError{Path: path, Linked: true})
	}
	probe, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case errors.Is(err, fs.ErrPermission):
		return false, &ForeignLockError{Path: path}
	case err != nil:
		return false, cause
	}
	defer probe.Close()
	opened, err := probe.Stat()
	if err != nil {
		return false, cause
	}
	if !os.SameFile(opened, info) {
		// Another process replaced the file meanwhile: open the new one.
		return true, nil
	}
	if r, _ := recorded(probe); alive(r) {
		return false, &ForeignLockError{Path: path, Held: true}
	}
	if err := flock(probe, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
			if !sameFile(probe, path) {
				// A contender of this account holds the old file only while it replaces it, and it already did: open the new one.
				return true, nil
			}
			return false, &ForeignLockError{Path: path, Held: true}
		}
		// The file system takes no lock through a read-only descriptor (NFS), so nothing proves the file free.
		return false, &ForeignLockError{Path: path}
	}
	if !sameFile(probe, path) {
		return true, nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, &ForeignLockError{Path: path}
	}
	return true, nil
}

// foreignHelp formats a ForeignLockError with Unix commands for inspecting or removing path.
func foreignHelp(path string, held bool) string {
	if held {
		return "Cannot write lock file " + path + " because it is held by a running process under another account (such as root). " +
			"Run `sudo lsof " + path + "` to find that process, stop it, and try again."
	}
	return "Lock file " + path + " belongs to another account (often root), so icebath cannot verify whether a process still holds it. " +
		"Check with `sudo lsof " + path + "`. If nothing is using it, remove it with `sudo rm " + path + "` and try again."
}

// unsafeCause returns cause when it already explains why the lock file is unsafe, and unsafe otherwise.
func unsafeCause(cause error, unsafe *UnsafeLockError) error {
	var known *UnsafeLockError
	if errors.As(cause, &known) {
		return cause
	}
	return unsafe
}

// sameFile reports whether path still resolves to the same underlying file as f.
func sameFile(f *os.File, path string) bool {
	mine, err := f.Stat()
	if err != nil {
		return false
	}
	named, err := os.Lstat(path)
	return err == nil && os.SameFile(mine, named)
}

// stillNames reports whether path still names the file f locked. Replacing a stale lock unlinks the old file, so a process that
// opened it before the replacement must not count a lock on it as the lock of the path.
func stillNames(f *os.File, path string) bool { return sameFile(f, path) }

// sweepBroken is a no-op outside Windows, where discard unlinks stale lock files directly.
func sweepBroken(string) {}
