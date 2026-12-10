//go:build linux

package proc

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// ReadSelf reads resident/anonymous memory from /proc/self/statm, open fds from /proc/self/fd, and peak RSS/CPU from getrusage.
func ReadSelf() Self {
	s := unknown()
	if data, err := os.ReadFile("/proc/self/statm"); err == nil {
		if fields := strings.Fields(string(data)); len(fields) >= 3 {
			resident, residentErr := strconv.ParseInt(fields[1], 10, 64)
			backed, backedErr := strconv.ParseInt(fields[2], 10, 64)
			if residentErr == nil && backedErr == nil && backed <= resident {
				page := int64(os.Getpagesize())
				s.Resident, s.Anonymous = resident*page, (resident-backed)*page
			}
		}
	}
	s.Files = openIn("/proc/self/fd")
	var r unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &r) == nil {
		if r.Maxrss > 0 {
			s.Peak = int64(r.Maxrss) * 1024
		}
		s.User = float64(r.Utime.Sec) + float64(r.Utime.Usec)/1e6
		s.System = float64(r.Stime.Sec) + float64(r.Stime.Usec)/1e6
	}
	return s
}
