//go:build darwin

package sqlitex

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// sidecarBudget caps how long a proc_info scan over process file descriptors waits before timing out.
const sidecarBudget = 5 * time.Second

// macOS proc_info constants and struct vnode_fdinfowithpath offsets (<sys/proc_info.h>) for amd64 and arm64.
const (
	// PROC_INFO_CALL_* syscalls.
	darwinListPids  = 1
	darwinPidInfo   = 2
	darwinPidFDInfo = 3
	// PROC_ALL_PIDS flavor.
	darwinAllPids = 1
	// PROC_PIDLISTFDS flavor and 8-byte struct proc_fdinfo size.
	darwinListFDs = 1
	darwinFDSize  = 8
	// PROX_FDTYPE_VNODE file descriptor type.
	darwinVnodeType = 1
	// PROC_PIDFDVNODEPATHINFO flavor.
	darwinVnodePath = 2
	// PROC_PIDFDVNODEPATHINFO_SIZE and field offsets for dev, ino, and path.
	darwinRecordSize = 1200
	darwinDevAt      = 24
	darwinInoAt      = 32
	darwinPathAt     = 176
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

// sidecarScan checks open files across all processes (or only this process when own is true) for unlinked/replaced WAL or SHM files.
func sidecarScan(path string, own bool) ([]SidecarHolder, error) {
	base := sidecarResolved(path)
	watched := []string{base + "-wal", base + "-shm"}
	var out []SidecarHolder
	err := darwinPass(own, func(pid int, id Identity, name string) {
		for _, literal := range watched {
			if strings.EqualFold(name, literal) && sidecarGone(id, literal) {
				out = append(out, SidecarHolder{PID: pid, Target: name})
				return
			}
		}
	})
	return out, err
}

// sidecarCount counts distinct processes with an open descriptor matching the resolved database identity.
func sidecarCount(path string) (int, bool) {
	database, ok := sidecarIdentity(sidecarResolved(path))
	if !ok {
		return 0, false
	}
	pids := map[int]bool{}
	if err := darwinPass(false, func(pid int, id Identity, _ string) {
		if id == database {
			pids[pid] = true
		}
	}); err != nil {
		return 0, false
	}
	return len(pids), true
}

// darwinPass runs darwinWalk with a sidecarBudget timeout, synchronizing visit calls so nothing runs after timeout.
func darwinPass(own bool, visit func(pid int, id Identity, name string)) error {
	ctx, cancel := context.WithTimeout(context.Background(), sidecarBudget)
	defer cancel()
	var mu sync.Mutex
	stopped := false
	done := make(chan error, 1)
	go func() {
		done <- darwinWalk(ctx, own, func(pid int, id Identity, name string) {
			mu.Lock()
			defer mu.Unlock()
			if !stopped {
				visit(pid, id, name)
			}
		})
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
	}
	mu.Lock()
	defer mu.Unlock()
	select {
	case err := <-done:
		return err
	default:
	}
	stopped = true
	return fmt.Errorf("Open-file scan timed out after %s while waiting for a kernel response.", sidecarBudget)
}

// darwinWalk invokes visit for each open vnode descriptor across visible processes (or this process when own is true).
func darwinWalk(ctx context.Context, own bool, visit func(pid int, id Identity, name string)) error {
	pids := []int{os.Getpid()}
	if !own {
		var err error
		if pids, err = darwinPids(); err != nil {
			return fmt.Errorf("Failed to list running processes: %w.", err)
		}
	}
	record := make([]byte, darwinRecordSize)
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return err
		}
		fds, err := darwinFDs(pid)
		if err != nil {
			if own {
				return fmt.Errorf("Failed to list open files for current process: %w.", err)
			}
			continue
		}
		for _, fd := range fds {
			if err := ctx.Err(); err != nil {
				return err
			}
			if id, name, ok := darwinVnode(pid, fd, record); ok {
				visit(pid, id, name)
			}
		}
	}
	return nil
}

// darwinProcInfo invokes the macOS proc_info syscall with buf and returns the byte count written.
func darwinProcInfo(call, pid, flavor int, arg uint64, buf []byte) (int, error) {
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, uintptr(call), uintptr(pid), uintptr(flavor), uintptr(arg),
		uintptr(unsafe.Pointer(unsafe.SliceData(buf))), uintptr(len(buf)))
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

// darwinPids lists visible process IDs, doubling the buffer from 32 KiB until the full list fits.
func darwinPids() ([]int, error) {
	for size := 32 << 10; ; size *= 2 {
		buf := make([]byte, size)
		used, err := darwinProcInfo(darwinListPids, darwinAllPids, 0, 0, buf)
		if err != nil {
			return nil, err
		}
		if used >= size {
			continue
		}
		var pids []int
		for at := 0; at+4 <= used; at += 4 {
			if pid := int(int32(binary.LittleEndian.Uint32(buf[at:]))); pid > 0 {
				pids = append(pids, pid)
			}
		}
		return pids, nil
	}
}

// darwinFDs lists vnode file descriptors for pid, doubling the buffer from 4 KiB until the list fits.
func darwinFDs(pid int) ([]int, error) {
	for size := 4096; ; size *= 2 {
		buf := make([]byte, size)
		used, err := darwinProcInfo(darwinPidInfo, pid, darwinListFDs, 0, buf)
		if err != nil {
			return nil, err
		}
		if used >= size {
			continue
		}
		var fds []int
		for at := 0; at+darwinFDSize <= used; at += darwinFDSize {
			if binary.LittleEndian.Uint32(buf[at+4:]) == darwinVnodeType {
				fds = append(fds, int(int32(binary.LittleEndian.Uint32(buf[at:]))))
			}
		}
		return fds, nil
	}
}

// darwinVnode reads the file identity and path for (pid, fd) into record, sign-extending the 32-bit device ID to match Stat_t.
func darwinVnode(pid, fd int, record []byte) (Identity, string, bool) {
	n, err := darwinProcInfo(darwinPidFDInfo, pid, darwinVnodePath, uint64(fd), record)
	if err != nil || n < darwinPathAt {
		return Identity{}, "", false
	}
	id := Identity{
		Dev: uint64(int32(binary.LittleEndian.Uint32(record[darwinDevAt:]))),
		Ino: binary.LittleEndian.Uint64(record[darwinInoAt:]),
	}
	name := record[darwinPathAt:n]
	if end := bytes.IndexByte(name, 0); end >= 0 {
		name = name[:end]
	}
	return id, string(name), true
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
