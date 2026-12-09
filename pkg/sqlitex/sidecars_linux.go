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

// sidecarScan scans /proc for open files whose path carries the " (deleted)" mark and names a log file of the database at path, and keeps
// those whose identity the path no longer holds. With own set it reads this process's open files alone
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

// sidecarLinkGone reports whether the open file behind the /proc descriptor link holds a generation that the watched path no longer names.
// A descriptor closed after the scan read it, or a process that ended in the meantime, keeps no generation alive and is no holder. Any
// other failure to look counts as a holder, so the check fails closed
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

// sidecarCount counts the processes with a descriptor whose /proc path is the database path with every link followed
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

// sidecarProc calls visit with the pid, the path the system gives, and the /proc link of every open file of every process whose
// descriptors this user may read, or of this process alone with own set. A process or descriptor that ends during the scan, or that this
// user may not inspect, is passed over. The error reports that /proc itself, or this process's own folder in it, could not be read
func sidecarProc(own bool, visit func(pid int, target, link string)) error {
	if own {
		return sidecarFDs(os.Getpid(), "/proc/self/fd", visit)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return fmt.Errorf("The open files of other processes can't be listed, because /proc can't be read: %w.", err)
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

// sidecarFDs calls visit for every descriptor listed in the folder, the fd folder of one process in /proc. The error reports a folder that
// can't be read
func sidecarFDs(pid int, dir string, visit func(pid int, target, link string)) error {
	fds, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("The open files of process %d can't be listed: %w.", pid, err)
	}
	for _, fd := range fds {
		link := filepath.Join(dir, fd.Name())
		if target, err := os.Readlink(link); err == nil {
			visit(pid, target, link)
		}
	}
	return nil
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
