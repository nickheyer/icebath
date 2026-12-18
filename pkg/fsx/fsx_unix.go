//go:build !windows

package fsx

import (
	"errors"
	"os"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// noFollow refuses symlinks when opening a lock file.
const noFollow = unix.O_NOFOLLOW

// tryLock attempts a non-blocking exclusive flock, returning false with nil error on contention.
func tryLock(f *os.File) (bool, error) {
	err := flock(f, unix.LOCK_EX|unix.LOCK_NB)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.EWOULDBLOCK), errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EACCES):
		return false, nil
	}
	return false, err
}

// unlock releases the advisory lock on f.
func unlock(f *os.File) error { return flock(f, unix.LOCK_UN) }

// lockSys is empty on Unix because flock requires no persistent caller memory.
type lockSys struct{}

// waitLock acquires an exclusive flock on w.f, blocking until available.
func waitLock(w *lockWait) error { return flock(w.f, unix.LOCK_EX) }

// Linked reports whether f still has a directory link (Nlink > 0).
// Re-locking forces network filesystems to invalidate cached metadata before f.Stat checks Nlink.
func Linked(f *os.File) bool {
	if _, err := tryLock(f); err != nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return !ok || st.Nlink > 0
}

// processGone reports whether no process exists for pid (permission errors still count as alive).
func processGone(pid int) bool { return errors.Is(unix.Kill(pid, 0), unix.ESRCH) }

// Held reports whether err indicates transient lock or sharing contention.
func Held(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EBUSY)
}

// Executable reports whether path resolves to an executable regular file.
func Executable(path string) bool { return IsFile(path) && unix.Access(path, unix.X_OK) == nil }

// syncDir flushes directory metadata so renames persist across crashes.
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// version returns an identity stamp (mtime, size, device, inode, ctime) and latest timestamp for path, or empty if missing.
func version(path string) (string, time.Time) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for err == unix.EINTR {
		err = unix.Stat(path, &st)
	}
	if err != nil {
		return "", time.Time{}
	}
	stamp := strconv.FormatInt(st.Mtim.Nano(), 10) + ":" + strconv.FormatInt(int64(st.Size), 10) + ":" + strconv.FormatUint(uint64(st.Dev), 10) +
		":" + strconv.FormatUint(uint64(st.Ino), 10) + ":" + strconv.FormatInt(st.Ctim.Nano(), 10)
	return stamp, time.Unix(0, max(st.Mtim.Nano(), st.Ctim.Nano()))
}

// identity returns the stamp version returns for path without the status change time, or empty if missing.
func identity(path string) string {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for err == unix.EINTR {
		err = unix.Stat(path, &st)
	}
	if err != nil {
		return ""
	}
	return strconv.FormatInt(st.Mtim.Nano(), 10) + ":" + strconv.FormatInt(int64(st.Size), 10) + ":" + strconv.FormatUint(uint64(st.Dev), 10) +
		":" + strconv.FormatUint(uint64(st.Ino), 10)
}
