//go:build !windows

package fsx

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A lock file is opened refusing a link planted in its place
const noFollow = unix.O_NOFOLLOW

// One attempt at the exclusive lock without waiting, false and no error when another handle holds it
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

// Releases the lock f holds
func unlock(f *os.File) error { return flock(f, unix.LOCK_UN) }

// lockSys is empty here, because flock writes into no caller memory after it returns.
type lockSys struct{}

// waitLock takes an exclusive lock on the wait's file, blocked in the system while another handle holds it.
func waitLock(w *lockWait) error { return flock(w.f, unix.LOCK_EX) }

// Whether the file whose lock f holds still has a name, asked of the file and not of its name. The lock is asked for again on the same
// handle: nothing changes where it is held, and on a network file system the request goes to the server and has the client forget what
// it kept of the file. Then the file is looked at through the handle: an error, as a server gives for a file removed there, or no link
// left means the name is gone, whatever the file system kept of the name. A file system that gives no lock twice tells nothing by
// that, and the look through the handle decides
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

func flock(f *os.File, how int) error {
	for {
		err := unix.Flock(int(f.Fd()), how)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return &fs.PathError{Op: "flock", Path: f.Name(), Err: err}
		}
	}
}

// Whether no process with the pid exists, one this process may not signal still counting as alive
func processGone(pid int) bool { return errors.Is(unix.Kill(pid, 0), unix.ESRCH) }

// Whether a failure is another program holding the file for a while
func Held(err error) bool {
	return errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EBUSY)
}

// Whether the path is a regular file this process may run, through links
func Executable(path string) bool { return IsFile(path) && unix.Access(path, unix.X_OK) == nil }

// Bytes this user may still store on the volume of the path and the size of the volume. false when the volume tells nothing
func Disk(path string) (free, total int64, ok bool) {
	var stat unix.Statfs_t
	if unix.Statfs(path, &stat) != nil || stat.Blocks == 0 {
		return 0, 0, false
	}
	free = int64(min(uint64(stat.Bavail)*uint64(stat.Bsize), math.MaxInt64))
	total = int64(min(uint64(stat.Blocks)*uint64(stat.Bsize), math.MaxInt64))
	return free, total, true
}

// Flushes a folder's entries, so a rename in it outlives a crash
func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
}

// Version of the file at path from one stat, empty when it is missing: its modification time and size, its device and inode, which a file
// put in its place does not share, and its change time, which moves with every write and change of its entry. And the later of the two
// times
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
