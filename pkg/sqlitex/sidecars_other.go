//go:build !linux && !darwin && !windows

package sqlitex

import (
	"errors"

	"golang.org/x/sys/unix"
)

// sidecarIdentity returns the identity of the file at path, following links. False when the file can't be found or read
func sidecarIdentity(path string) (Identity, bool) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil {
		return Identity{}, false
	}
	return Identity{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, true
}

// sidecarScan finds no holder on this system. The BSDs and the other systems here give no path for the files a process has open, its own
// included, so nothing can tell which open file was a log of the database. SQLite's own locks remain what keeps a second log from being
// played into the database
func sidecarScan(string, bool) ([]SidecarHolder, error) {
	return nil, nil
}

// sidecarCount reports false: this system gives no way to list the files another process has open
func sidecarCount(string) (int, bool) {
	return 0, false
}

// sidecarStat returns the identity and the size of the file behind a descriptor of this process
func sidecarStat(fd int) (Identity, int64, error) {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	if err != nil {
		return Identity{}, 0, err
	}
	return Identity{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, int64(st.Size), nil
}

// sidecarRead reads into p from offset off of the file behind a descriptor of this process. A positioned read moves no file offset, so the
// connection that owns the descriptor reads and writes on as before, and nothing here ever closes the descriptor
func sidecarRead(fd int, p []byte, off int64) (int, error) {
	n, err := unix.Pread(fd, p, off)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Pread(fd, p, off)
	}
	return n, err
}
