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

// sidecarBudget bounds one pass over the open files of every process. One question about one open file can block in the kernel for good,
// for example on a network share whose server went away, and no check between questions can end that wait. The pass therefore runs on a
// goroutine of its own, and the caller stops waiting for it at the budget
const sidecarBudget = 5 * time.Second

// The proc_info system call of macOS, which libproc's proc_listpids, proc_pidinfo and proc_pidfdinfo call, and the record layout it
// returns for a descriptor. The offsets are those of struct vnode_fdinfowithpath in <sys/proc_info.h>: a 24-byte proc_fileinfo, then
// vinfo_stat with the 32-bit device number first and the 64-bit inode number at its offset 8, then the path at offset 152 of
// vnode_info_path. They hold on both amd64 and arm64, which share one layout and little-endian byte order
const (
	// darwinListPids, darwinPidInfo and darwinPidFDInfo are the PROC_INFO_CALL_LISTPIDS, PROC_INFO_CALL_PIDINFO and
	// PROC_INFO_CALL_PIDFDINFO calls
	darwinListPids  = 1
	darwinPidInfo   = 2
	darwinPidFDInfo = 3
	// darwinAllPids is PROC_ALL_PIDS, the list of every process the caller may see
	darwinAllPids = 1
	// darwinListFDs is PROC_PIDLISTFDS, the descriptors of one process as struct proc_fdinfo records of 8 bytes: the descriptor number,
	// then its type
	darwinListFDs = 1
	darwinFDSize  = 8
	// darwinVnodeType is PROX_FDTYPE_VNODE, the type of a descriptor on a file
	darwinVnodeType = 1
	// darwinVnodePath is PROC_PIDFDVNODEPATHINFO, the record that describes a file descriptor with its path
	darwinVnodePath = 2
	// darwinRecordSize is PROC_PIDFDVNODEPATHINFO_SIZE, and darwinDevAt, darwinInoAt and darwinPathAt are where the record keeps the
	// device number, the inode number and the path
	darwinRecordSize = 1200
	darwinDevAt      = 24
	darwinInoAt      = 32
	darwinPathAt     = 176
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

// sidecarScan asks the kernel for every open file of every process, or of this process alone with own set, and keeps the files whose
// last path names a log file of the database at path while the path no longer holds their identity. macOS keeps the last path of a
// removed file and marks nothing, so only the identity tells a removed generation from the file now at the path. The kernel reports the
// path with every link resolved, such as /private/var for /var, and macOS file systems ignore case by default, so the watched paths are
// resolved and compared without regard to case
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

// sidecarCount counts the processes with an open file whose identity is that of the database file, its links followed. The kernel gives
// the path the way the opener spelled it, so the identity decides and not the path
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

// darwinPass runs darwinWalk on a goroutine of its own and waits for it at most sidecarBudget. visit runs on that goroutine under a mutex,
// and never again once darwinPass returned, so the caller reads what visit gathered without a race. After the budget the walk stops at
// its next check of its context, which comes as soon as the kernel answers the question it waits on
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
	return fmt.Errorf("The open files of the processes on this computer could not be read within %s, because the system did not answer "+
		"about one of them, so the scan stopped early.", sidecarBudget)
}

// darwinWalk calls visit with every open file of every process the kernel lists, or of this process alone with own set, and stops when
// ctx is done. A process that ended, or that this user may not inspect, is passed over, and so is a descriptor that is not a file
func darwinWalk(ctx context.Context, own bool, visit func(pid int, id Identity, name string)) error {
	pids := []int{os.Getpid()}
	if !own {
		var err error
		if pids, err = darwinPids(); err != nil {
			return fmt.Errorf("The processes on this computer can't be listed: %w.", err)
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
				return fmt.Errorf("The open files of this process can't be listed: %w.", err)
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

// darwinProcInfo runs one proc_info call with buf as its buffer and returns the bytes the kernel wrote
func darwinProcInfo(call, pid, flavor int, arg uint64, buf []byte) (int, error) {
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, uintptr(call), uintptr(pid), uintptr(flavor), uintptr(arg),
		uintptr(unsafe.Pointer(unsafe.SliceData(buf))), uintptr(len(buf)))
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

// darwinPids lists the id of every process the kernel names to this user, through a buffer that doubles from 32 KiB until the list fits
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

// darwinFDs lists the descriptors of the process that refer to files, through a buffer that doubles from 4 KiB until the list fits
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

// darwinVnode reads the identity and the last path of the file behind one descriptor of the process into record, which holds
// darwinRecordSize bytes. Both stay readable after the file's name is removed. The device number is widened the way Stat_t's signed
// device number is, so the identity equals the one sidecarIdentity gives for the same file. False when the descriptor closed or is not a
// file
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
