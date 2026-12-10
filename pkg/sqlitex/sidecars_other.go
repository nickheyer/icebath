//go:build !linux && !darwin && !windows

package sqlitex

import (
	"errors"

	"golang.org/x/sys/unix"
)

// sidecarIdentity returns the device and inode numbers for path (following symlinks), or false on error.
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

// sidecarScan returns no holders on platforms that do not expose open file paths per descriptor.
func sidecarScan(string, bool) ([]SidecarHolder, error) {
	return nil, nil
}

// sidecarCount returns false on platforms that cannot enumerate open files across processes.
func sidecarCount(string) (int, bool) {
	return 0, false
}

// sidecarStat returns the identity and size of the file behind fd.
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

// sidecarRead performs a positioned read (pread) on fd without altering its file offset or closing fd.
func sidecarRead(fd int, p []byte, off int64) (int, error) {
	n, err := unix.Pread(fd, p, off)
	for errors.Is(err, unix.EINTR) {
		n, err = unix.Pread(fd, p, off)
	}
	return n, err
}
