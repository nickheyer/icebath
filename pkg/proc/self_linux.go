//go:build linux

package proc

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// What Linux says of this process: resident and anonymous pages from /proc/self/status, the descriptors open in /proc/self/fd, and the
// most it was resident and its processor time from getrusage, which counts the most in kilobytes
func ReadSelf() Self {
	s := unknown()
	if data, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.Lines(string(data)) {
			name, rest, ok := strings.Cut(line, ":")
			fields := strings.Fields(rest)
			if !ok || len(fields) == 0 {
				continue
			}
			kb, err := strconv.ParseInt(fields[0], 10, 64)
			if err != nil {
				continue
			}
			switch name {
			case "VmRSS":
				s.Resident = kb << 10
			case "RssAnon":
				s.Anonymous = kb << 10
			}
		}
	}
	// The read of the folder holds one descriptor of its own, which is not counted
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		s.Files = int64(max(len(entries)-1, 0))
	}
	var r unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &r) == nil {
		s.Peak = int64(r.Maxrss) * 1024
		s.User = float64(r.Utime.Sec) + float64(r.Utime.Usec)/1e6
		s.System = float64(r.Stime.Sec) + float64(r.Stime.Usec)/1e6
	}
	return s
}
