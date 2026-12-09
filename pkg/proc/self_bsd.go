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
	// kernProcPID selects one process by id in the OpenBSD kern.proc sysctl and the NetBSD kern.proc2 sysctl
	kernProcPID = 1
	// fMaxFD is F_MAXFD, the NetBSD fcntl command that returns the top descriptor number in use
	fMaxFD = 0xb
)

// kernelSelf reads the figures a BSD kernel reports about this process through sysctl. The process record that ps reads gives the pages
// resident now. FreeBSD also lists the memory map, for the anonymous part, and the descriptor table. NetBSD reports the top descriptor
// number in use, and poll counts the descriptors open below it. DragonFly and OpenBSD have poll count them below the limit on open files
func kernelSelf(s *Self) {
	pid, page := os.Getpid(), int64(unix.Getpagesize())
	switch runtime.GOOS {
	case "freebsd":
		// kinfo_proc has two ints and eight pointers ahead of the process id, and a pointer-sized ki_size ahead of the resident pages,
		// which are pointer-sized too, so both offsets follow the word size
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
		// kinfo_proc has the process id at byte 220, the mapped size in bytes at 312 and the resident pages at 320. The mapped size bounds
		// the resident pages, which checks the end of the layout
		if record := procRecord(220, 328, "kern.proc.pid", pid); record != nil {
			mapped, pages := int64(binary.NativeEndian.Uint64(record[312:])), int64(binary.NativeEndian.Uint64(record[320:]))
			if pages > 0 && pages*page <= mapped {
				s.Resident = pages * page
			}
		}
		s.Files = openBelow(descriptorLimit("kern.maxfilesperproc"))
	case "netbsd":
		// kinfo_proc2 has the process id at byte 116 and the resident pages at 432, and the call asks the kernel for the first 436 bytes
		if record := procRecord(116, 436, "kern.proc2", kernProcPID, pid, 436, 1); record != nil {
			s.Resident = int64(int32(binary.NativeEndian.Uint32(record[432:]))) * page
		}
		if top, err := unix.FcntlInt(0, fMaxFD, 0); err == nil {
			s.Files = openBelow(top + 1)
		}
	case "openbsd":
		// kinfo_proc has the process id at byte 108 and the resident pages at 384, and the call asks the kernel for the first 388 bytes
		if record := procRecord(108, 388, "kern.proc", kernProcPID, pid, 388, 1); record != nil {
			s.Resident = int64(int32(binary.NativeEndian.Uint32(record[384:]))) * page
		}
		s.Files = openBelow(descriptorLimit("kern.maxfiles"))
	}
}

// procRecord reads the record a BSD kernel returns for this process through the named sysctl. It returns nil unless the record has at
// least need bytes and this process id at byte pidAt, which confirms the layout the other offsets assume
func procRecord(pidAt, need int, name string, args ...int) []byte {
	record, err := sysctlRead(name, args...)
	if err != nil || len(record) < max(need, pidAt+4) || int(int32(binary.NativeEndian.Uint32(record[pidAt:]))) != os.Getpid() {
		return nil
	}
	return record
}

// sysctlRead reads a sysctl value and tries again when the value grew between the call that sizes the buffer and the call that fills it
func sysctlRead(name string, args ...int) ([]byte, error) {
	for range 3 {
		value, err := unix.SysctlRaw(name, args...)
		if !errors.Is(err, unix.ENOMEM) {
			return value, err
		}
	}
	return nil, unix.ENOMEM
}

// freebsdAnonymous returns the bytes resident in the mappings with an anonymous memory object, counted from the packed kinfo_vmentry
// records in kern.proc.vmmap: each record starts with its size and its type, and keeps its resident pages at byte 48. Types 1, 3 and 5
// are KVME_TYPE_DEFAULT, KVME_TYPE_SWAP and KVME_TYPE_PHYS. It returns -1 when the map can't be read or the kernel is set to skip
// counting resident pages there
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

// freebsdFiles counts the descriptors in the packed kinfo_file records in kern.proc.filedesc: each record starts with its size and keeps
// its descriptor number at byte 8. The working folder, the root folder, the program file and the other entries with no descriptor carry
// a negative number and are left out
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

// descriptorLimit returns the count of descriptor numbers this process may use: the soft limit on open files, capped by the kernel limit
// in the named sysctl. It returns -1 when either limit can't be read, so a limit with no bound never sets the count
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

// openBelow counts the descriptors open under limit, asking poll about them in batches with no wait. poll marks each descriptor that is
// not open with POLLNVAL. It returns -1 when limit is negative or poll fails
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
