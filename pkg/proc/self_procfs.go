//go:build unix && !linux && !darwin && !freebsd && !dragonfly && !netbsd && !openbsd

package proc

import (
	"encoding/binary"
	"os"
	"runtime"
	"strconv"
)

// kernelSelf reads resident memory, anonymous memory (illumos/Solaris xmap), and open fd counts from /proc.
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
		// AIX psinfo offsets: 64-bit pid at 32, 64-bit RSS KiB at 88.
		if len(psinfo) >= 96 && int64(binary.NativeEndian.Uint64(psinfo[32:])) == int64(pid) {
			s.Resident = int64(binary.NativeEndian.Uint64(psinfo[88:])) * 1024
		}
	default:
		// illumos/Solaris psinfo offsets: 32-bit pid at 8, 64-bit RSS KiB at 56.
		if len(psinfo) >= 64 && int(int32(binary.NativeEndian.Uint32(psinfo[8:]))) == pid {
			s.Resident = int64(binary.NativeEndian.Uint64(psinfo[56:])) * 1024
			s.Anonymous = anonymousMapped(dir + "/xmap")
		}
	}
}

// anonymousMapped sums anonymous resident bytes across 216-byte prxmap_t records in /proc/<pid>/xmap.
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
