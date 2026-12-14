//go:build !windows

package sqlitex

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openNew creates a new private (0600) read-write file at path, refusing existing files and symlinks.
func openNew(path string) (*os.File, error) {
	made, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	if err := made.Chmod(0o600); err != nil {
		made.Close()
		os.Remove(path)
		return nil, err
	}
	return made, nil
}

// create creates a private (0600) file at path, refusing existing files and symlinks.
// Mode 0600 is enforced via Chmod after open so umask cannot strip owner write permission.
func create(path string) error {
	made, err := openNew(path)
	if err != nil {
		return err
	}
	if err := made.Close(); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// headerOf reads up to n bytes from path without dropping POSIX locks held by this process.
// It uses pread on an already-open descriptor if one exists, or opens and closes a new descriptor otherwise.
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

// preadOn reads up to n bytes from fd after verifying before and after that fd still refers to (dev, ino).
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

// refers reports whether fd currently refers to (dev, ino).
func refers(fd int, dev, ino uint64) bool {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	return err == nil && uint64(st.Dev) == dev && uint64(st.Ino) == ino
}

// heldHere reports whether this process has path (resolved past symlinks) or any of its sidecars open.
// known is false if open descriptors cannot be enumerated or an existing file cannot be stat'd.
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
			if isSafeOpenFD(d.FD) {
				continue
			}
			if d.Dev == uint64(st.Dev) && d.Ino == uint64(st.Ino) {
				return true, true
			}
		}
	}
	return false, true
}
