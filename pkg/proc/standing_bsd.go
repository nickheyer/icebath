//go:build freebsd || dragonfly || netbsd || openbsd

package proc

import (
	"encoding/binary"
	"errors"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// startDrift is zero on BSD because sysctl kinfo_proc reports exact microsecond start timestamps.
const startDrift = 0

// bsdProc reads zombie state and microsecond start time for pid via each BSD's process sysctl.
// ended is true when the kernel reports the process no longer exists.
func bsdProc(pid int) (zombie bool, start int64, known, ended bool) {
	switch runtime.GOOS {
	case "freebsd":
		word := int(unsafe.Sizeof(uintptr(0)))
		tvSize := int(unsafe.Sizeof(unix.Timeval{}))
		pidAt := 8 + 8*word
		startAt := 224 + 14*word
		statAt := 228 + 16*word + 2*tvSize
		record, err := sysctlRead("kern.proc.pid", pid)
		if errors.Is(err, unix.ESRCH) || (err == nil && len(record) == 0) {
			return false, 0, false, true
		}
		if err != nil || len(record) < statAt+1 || int(int32(binary.NativeEndian.Uint32(record[pidAt:]))) != pid {
			return false, 0, false, false
		}
		// SZOMB == 5 in FreeBSD sys/proc.h.
		if record[statAt] == 5 {
			return true, 0, false, false
		}
		var tv unix.Timeval
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&tv)), tvSize), record[startAt:startAt+tvSize])
		return false, int64(tv.Sec)*1_000_000 + int64(tv.Usec), true, false
	case "dragonfly":
		record, err := sysctlRead("kern.proc.pid", pid)
		if errors.Is(err, unix.ESRCH) || (err == nil && len(record) == 0) {
			return false, 0, false, true
		}
		if err != nil || len(record) < 224 || int(int32(binary.NativeEndian.Uint32(record[220:]))) != pid {
			return false, 0, false, false
		}
		// SZOMB == 4 in DragonFly sys/proc_common.h.
		if int32(binary.NativeEndian.Uint32(record[12:])) == 4 {
			return true, 0, false, false
		}
		var tv unix.Timeval
		tvSize := int(unsafe.Sizeof(tv))
		copy(unsafe.Slice((*byte)(unsafe.Pointer(&tv)), tvSize), record[96:96+tvSize])
		return false, int64(tv.Sec)*1_000_000 + int64(tv.Usec), true, false
	case "netbsd":
		record, err := sysctlRead("kern.proc2", kernProcPID, pid, 464, 1)
		if errors.Is(err, unix.ESRCH) || (err == nil && len(record) == 0) {
			return false, 0, false, true
		}
		if err != nil || len(record) < 464 || int(int32(binary.NativeEndian.Uint32(record[116:]))) != pid {
			return false, 0, false, false
		}
		// SDYING == 3, SZOMB == 5, SDEAD == 6 in NetBSD sys/proc.h.
		switch int8(record[360]) {
		case 3, 5, 6:
			return true, 0, false, false
		}
		if int64(binary.NativeEndian.Uint64(record[448:])) == 0 {
			return false, 0, false, false
		}
		sec := int64(binary.NativeEndian.Uint32(record[456:]))
		usec := int64(binary.NativeEndian.Uint32(record[460:]))
		return false, sec*1_000_000 + usec, true, false
	case "openbsd":
		record, err := sysctlRead("kern.proc", kernProcPID, pid, 424, 1)
		if errors.Is(err, unix.ESRCH) || (err == nil && len(record) == 0) {
			return false, 0, false, true
		}
		if err != nil || len(record) < 420 || int(int32(binary.NativeEndian.Uint32(record[108:]))) != pid {
			return false, 0, false, false
		}
		// SZOMB == 5, SDEAD == 6 in OpenBSD sys/proc.h.
		switch int8(record[304]) {
		case 5, 6:
			return true, 0, false, false
		}
		if int64(binary.NativeEndian.Uint64(record[400:])) == 0 {
			return false, 0, false, false
		}
		sec := int64(binary.NativeEndian.Uint64(record[408:]))
		usec := int64(binary.NativeEndian.Uint32(record[416:]))
		return false, sec*1_000_000 + usec, true, false
	}
	return false, 0, false, false
}

// StartTime returns the process start time in microseconds since the Unix epoch via sysctl.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	_, start, known, _ := bsdProc(pid)
	return start, known
}

// Zombie reports whether pid is a zombie process.
func Zombie(pid int) bool {
	if pid <= 0 {
		return false
	}
	zombie, _, _, _ := bsdProc(pid)
	return zombie
}

// Standing reports whether pid is alive (non-zombie), its start time, and whether start time was readable.
func Standing(pid int) (bool, int64, bool) {
	if !Running(pid) {
		return false, 0, false
	}
	zombie, start, known, ended := bsdProc(pid)
	if ended || zombie {
		return false, 0, false
	}
	return true, start, known
}
