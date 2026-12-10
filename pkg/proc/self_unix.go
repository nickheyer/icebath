//go:build unix && !linux && !darwin

package proc

import (
	"runtime"

	"golang.org/x/sys/unix"
)

// ReadSelf gathers CPU time and peak RSS via getrusage, then populates resident memory and open fds via kernelSelf.
func ReadSelf() Self {
	s := unknown()
	var r unix.Rusage
	if unix.Getrusage(unix.RUSAGE_SELF, &r) == nil {
		if r.Maxrss > 0 {
			s.Peak = int64(r.Maxrss) * peakUnit()
		}
		s.User = float64(r.Utime.Sec) + float64(r.Utime.Usec)/1e6
		s.System = float64(r.Stime.Sec) + float64(r.Stime.Usec)/1e6
	}
	kernelSelf(&s)
	return s
}

// peakUnit returns the multiplier to convert rusage.Maxrss to bytes on this Unix OS.
func peakUnit() int64 {
	if runtime.GOOS == "illumos" || runtime.GOOS == "solaris" {
		return int64(unix.Getpagesize())
	}
	return 1024
}
