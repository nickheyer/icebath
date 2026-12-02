//go:build darwin

package proc

import (
	"os"

	"golang.org/x/sys/unix"
)

// What macOS says of this process: the descriptors open in /dev/fd, and the most it was resident and its processor time from getrusage,
// which counts the most in bytes. The memory resident now is not said without the system's own libraries
func ReadSelf() Self {
	s := unknown()
	// The read of the folder holds one descriptor of its own, which is not counted
	if entries, err := os.ReadDir("/dev/fd"); err == nil {
		s.Files = int64(max(len(entries)-1, 0))
	}
	var r unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &r) == nil {
		s.Peak = int64(r.Maxrss)
		s.User = float64(r.Utime.Sec) + float64(r.Utime.Usec)/1e6
		s.System = float64(r.Stime.Sec) + float64(r.Stime.Usec)/1e6
	}
	return s
}
