//go:build freebsd || dragonfly || netbsd || openbsd

package proc

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// KERN_PROC_PID selector for OpenBSD kern.proc and NetBSD kern.proc2.
	kernProcPID = 1
	// F_MAXFD fcntl command on NetBSD returning the highest open descriptor.
	fMaxFD = 0xb
)

// kernelSelf populates resident memory, anonymous memory (FreeBSD), and open descriptor counts via BSD sysctls.
func kernelSelf(s *Self) {
	pid, page := os.Getpid(), int64(unix.Getpagesize())
	switch runtime.GOOS {
	case "freebsd":
		// Compute word-size-dependent offsets for pid and resident pages in FreeBSD kinfo_proc.
		word := int(unsafe.Sizeof(uintptr(0)))
		if record := procRecord(8+8*word, 192+10*word, "kern.proc.pid", pid); record != nil {
			if word == 8 {
				s.Resident = int64(binary.NativeEndian.Uint64(record[192+9*word:])) * page
			} else {
				s.Resident = int64(int32(binary.NativeEndian.Uint32(record[192+9*word:]))) * page
			}
		}
		s.Anonymous = freebsdAnonymous(pid, page)
		s.Files = freebsdFiles(pid)
	case "dragonfly":
		// DragonFly kinfo_proc offsets: pid at 220, vm_map.size at 312, rss pages at 320.
		if record := procRecord(220, 328, "kern.proc.pid", pid); record != nil {
			mapped, pages := int64(binary.NativeEndian.Uint64(record[312:])), int64(binary.NativeEndian.Uint64(record[320:]))
			if pages > 0 && pages*page <= mapped {
				s.Resident = pages * page
			}
		}
		s.Files = openBelow(descriptorLimit("kern.maxfilesperproc"))
	case "netbsd":
		// NetBSD kinfo_proc2 offsets: pid at 116, rss pages at 432.
		if record := procRecord(116, 436, "kern.proc2", kernProcPID, pid, 436, 1); record != nil {
			s.Resident = int64(int32(binary.NativeEndian.Uint32(record[432:]))) * page
		}
		if top, err := unix.FcntlInt(0, fMaxFD, 0); err == nil {
			s.Files = openBelow(top + 1)
		}
	case "openbsd":
		// OpenBSD kinfo_proc offsets: pid at 108, rss pages at 384.
		if record := procRecord(108, 388, "kern.proc", kernProcPID, pid, 388, 1); record != nil {
			s.Resident = int64(int32(binary.NativeEndian.Uint32(record[384:]))) * page
		}
		s.Files = openBelow(descriptorLimit("kern.maxfiles"))
	}
}

// procRecord reads a kinfo_proc sysctl record and verifies its minimum length and pid offset.
func procRecord(pidAt, need int, name string, args ...int) []byte {
	record, err := sysctlRead(name, args...)
	if err != nil || len(record) < max(need, pidAt+4) || int(int32(binary.NativeEndian.Uint32(record[pidAt:]))) != os.Getpid() {
		return nil
	}
	return record
}

// sysctlRead reads a sysctl buffer, retrying briefly on ENOMEM if the output grows.
func sysctlRead(name string, args ...int) ([]byte, error) {
	for range 3 {
		value, err := unix.SysctlRaw(name, args...)
		if !errors.Is(err, unix.ENOMEM) {
			return value, err
		}
	}
	return nil, unix.ENOMEM
}

// freebsdAnonymous sums resident anonymous pages (KVME_TYPE_DEFAULT/SWAP/PHYS) from kern.proc.vmmap.
func freebsdAnonymous(pid int, page int64) int64 {
	if skip, err := unix.SysctlUint32("kern.proc_vmmap_skip_resident_count"); err == nil && skip != 0 {
		return -1
	}
	records, err := sysctlRead("kern.proc.vmmap", pid)
	if err != nil {
		return -1
	}
	var pages int64
	for at := 0; at < len(records); {
		if len(records)-at < 52 {
			return -1
		}
		size := int(int32(binary.NativeEndian.Uint32(records[at:])))
		if size < 52 || at+size > len(records) {
			return -1
		}
		switch int32(binary.NativeEndian.Uint32(records[at+4:])) {
		case 1, 3, 5:
			pages += int64(int32(binary.NativeEndian.Uint32(records[at+48:])))
		}
		at += size
	}
	return pages * page
}

// freebsdFiles counts entries with non-negative fd numbers in kern.proc.filedesc.
func freebsdFiles(pid int) int64 {
	records, err := sysctlRead("kern.proc.filedesc", pid)
	if err != nil {
		return -1
	}
	var open int64
	for at := 0; at < len(records); {
		if len(records)-at < 12 {
			return -1
		}
		size := int(int32(binary.NativeEndian.Uint32(records[at:])))
		if size < 12 || at+size > len(records) {
			return -1
		}
		if int32(binary.NativeEndian.Uint32(records[at+8:])) >= 0 {
			open++
		}
		at += size
	}
	return open
}

// descriptorLimit returns the smaller of RLIMIT_NOFILE soft limit and the kernel sysctl cap, or -1 on error.
func descriptorLimit(name string) int {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		return -1
	}
	kernel, err := unix.SysctlUint32(name)
	if err != nil {
		return -1
	}
	return int(min(uint64(limit.Cur), uint64(kernel), math.MaxInt32))
}

// openBelow probes file descriptors [0, limit) in batches using non-blocking poll, excluding POLLNVAL.
func openBelow(limit int) int64 {
	if limit < 0 {
		return -1
	}
	batch := make([]unix.PollFd, min(limit, 1024))
	var open int64
	for start := 0; start < limit; start += len(batch) {
		fds := batch[:min(len(batch), limit-start)]
		for i := range fds {
			fds[i] = unix.PollFd{Fd: int32(start + i)}
		}
		for {
			_, err := unix.Poll(fds, 0)
			if err == nil {
				break
			}
			if !errors.Is(err, unix.EINTR) {
				return -1
			}
		}
		for _, fd := range fds {
			if fd.Revents&unix.POLLNVAL == 0 {
				open++
			}
		}
	}
	return open
}
