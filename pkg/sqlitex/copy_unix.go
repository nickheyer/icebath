//go:build !windows

package sqlitex

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// create makes the file at path that a copy is written into, readable and writable by its owner alone. It refuses a path that is taken
// already, a symbolic link included, so a copy never writes through a link planted at its name and never removes a file it did not make.
// The mode is set once more through the new descriptor, because a umask that takes the owner's own bits away would leave a copy SQLite
// can't write. Closing that descriptor releases no lock, as nothing else in this process has the new file open
func create(path string) error {
	made, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	err = made.Chmod(0o600)
	if closed := made.Close(); err == nil {
		err = closed
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// headerOf reads the first n bytes of the file at path, fewer when the file is shorter, and keeps every POSIX lock this process holds on
// the file. The system releases all of those locks as soon as any descriptor of this process on the file closes, so the read goes with
// pread through a descriptor of this process already open on the file when there is one, and opens and closes a descriptor of its own
// only when there is none, as this process then holds no lock on the file to lose. False when the file is not a regular file or can't be
// read, and when the descriptors of this process can't be listed
func headerOf(path string, n int) ([]byte, bool) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, false
	}
	dev, ino := uint64(st.Dev), uint64(st.Ino)
	own, listed := OwnDescriptors()
	if !listed {
		return nil, false
	}
	seen := false
	for _, d := range own {
		if d.Dev != dev || d.Ino != ino {
			continue
		}
		seen = true
		if head, ok := preadOn(d.FD, dev, ino, n); ok {
			return head, true
		}
	}
	if seen {
		return nil, false
	}
	return readOnce(path, 0, n)
}

// preadOn reads the first n bytes of a file through the descriptor fd, which must refer to the file with the device and inode numbers
// before the read and after it, because the number may have been closed and handed to another file since the descriptors were listed
func preadOn(fd int, dev, ino uint64, n int) ([]byte, bool) {
	if !refers(fd, dev, ino) {
		return nil, false
	}
	buf := make([]byte, n)
	got, err := unix.Pread(fd, buf, 0)
	for errors.Is(err, unix.EINTR) {
		got, err = unix.Pread(fd, buf, 0)
	}
	if err != nil || got < 0 || !refers(fd, dev, ino) {
		return nil, false
	}
	return buf[:got], true
}

// refers reports whether the descriptor fd refers to the file with the device and inode numbers at this moment
func refers(fd int, dev, ino uint64) bool {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	return err == nil && uint64(st.Dev) == dev && uint64(st.Ino) == ino
}

// heldHere reports whether a descriptor of this process is open on the database at path, its links followed, or on a journal beside it,
// such as a connection of a store this process keeps. known is false when the descriptors of this process can't be listed, or a file of
// the database is there and can't be identified
func heldHere(path string) (held, known bool) {
	own, listed := OwnDescriptors()
	if !listed {
		return false, false
	}
	for _, member := range foreignFamily(path) {
		info, err := os.Stat(member)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return false, false
		}
		for _, d := range own {
			if d.Dev == uint64(st.Dev) && d.Ino == uint64(st.Ino) {
				return true, true
			}
		}
	}
	return false, true
}
