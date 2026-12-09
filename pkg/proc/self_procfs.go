//go:build unix && !linux && !darwin && !freebsd && !dragonfly && !netbsd && !openbsd

package proc

import (
	"encoding/binary"
	"os"
	"runtime"
	"strconv"
)

// kernelSelf reads the figures that /proc gives for this process on illumos, Solaris and AIX. psinfo gives the memory resident now, the
// xmap file on illumos and Solaris gives the anonymous part, and the fd folder lists the descriptors open
func kernelSelf(s *Self) {
	pid := os.Getpid()
	dir := "/proc/" + strconv.Itoa(pid)
	s.Files = openIn(dir + "/fd")
	psinfo, err := os.ReadFile(dir + "/psinfo")
	if err != nil {
		return
	}
	switch runtime.GOOS {
	case "aix":
		// AIX psinfo has the process id in 64 bits at byte 32 and the resident kilobytes in 64 bits at byte 88
		if len(psinfo) >= 96 && int64(binary.NativeEndian.Uint64(psinfo[32:])) == int64(pid) {
			s.Resident = int64(binary.NativeEndian.Uint64(psinfo[88:])) * 1024
		}
	default:
		// psinfo on illumos and Solaris has the process id in 32 bits at byte 8 and the resident kilobytes in 64 bits at byte 56
		if len(psinfo) >= 64 && int(int32(binary.NativeEndian.Uint32(psinfo[8:]))) == pid {
			s.Resident = int64(binary.NativeEndian.Uint64(psinfo[56:])) * 1024
			s.Anonymous = anonymousMapped(dir + "/xmap")
		}
	}
}

// anonymousMapped returns the bytes of anonymous memory resident in the mappings an xmap file lists on illumos and Solaris, or -1 when
// the file can't be read. Each prxmap_t record is 216 bytes, with the page size in 32 bits at byte 92 and the resident anonymous pages
// in 64 bits at byte 128
func anonymousMapped(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 || len(data)%216 != 0 {
		return -1
	}
	var anonymous int64
	for at := 0; at < len(data); at += 216 {
		page := int64(int32(binary.NativeEndian.Uint32(data[at+92:])))
		if page <= 0 {
			return -1
		}
		anonymous += int64(binary.NativeEndian.Uint64(data[at+128:])) * page
	}
	return anonymous
}
