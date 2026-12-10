//go:build linux

package sqlitex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

// sidecarScan searches /proc for descriptors marked " (deleted)" matching path's WAL or SHM sidecars when their identity no longer matches disk.
func sidecarScan(path string, own bool) ([]SidecarHolder, error) {
	watched := sidecarWatched(path)
	var out []SidecarHolder
	err := sidecarProc(own, func(pid int, target, link string) {
		if !strings.Contains(target, deletedMark) {
			return
		}
		literal, ok := watched[sidecarCanonical(target)]
		if ok && sidecarLinkGone(link, literal) {
			out = append(out, SidecarHolder{PID: pid, Target: target})
		}
	})
	return out, err
}

// sidecarLinkGone reports whether link refers to an open file with an identity differing from watched (failing closed on unexpected stat errors).
func sidecarLinkGone(link, watched string) bool {
	var st unix.Stat_t
	err := unix.Stat(link, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(link, &st)
	}
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ESRCH):
		return false
	case err != nil:
		return true
	}
	return sidecarGone(Identity{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, watched)
}

// sidecarCount counts distinct processes in /proc with an open descriptor targeting the resolved database path.
func sidecarCount(path string) (int, bool) {
	target := sidecarResolved(path)
	pids := map[int]bool{}
	err := sidecarProc(false, func(pid int, link, _ string) {
		if link == target {
			pids[pid] = true
		}
	})
	if err != nil {
		return 0, false
	}
	return len(pids), true
}

// sidecarProc invokes visit for each readable open file descriptor across /proc (or /proc/self/fd if own is true).
func sidecarProc(own bool, visit func(pid int, target, link string)) error {
	if own {
		return sidecarFDs(os.Getpid(), "/proc/self/fd", visit)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fmt.Errorf("Cannot enumerate open files because /proc is unreadable: %w.", err)
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		sidecarFDs(pid, filepath.Join("/proc", entry.Name(), "fd"), visit)
	}
	return nil
}

// sidecarFDs invokes visit for each descriptor symlink inside dir (/proc/<pid>/fd).
func sidecarFDs(pid int, dir string, visit func(pid int, target, link string)) error {
	fds, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("Cannot list open files for PID %d: %w.", pid, err)
	}
	for _, fd := range fds {
		link := filepath.Join(dir, fd.Name())
		if target, err := os.Readlink(link); err == nil {
			visit(pid, target, link)
		}
	}
	return nil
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
