//go:build unix && !linux && !darwin

package proc

import (
	"runtime"

	"golang.org/x/sys/unix"
)

// ReadSelf reads the figures the BSDs, illumos, Solaris and AIX report about this process. getrusage gives the processor time and the
// most memory ever resident, which AIX and the BSDs count in kilobytes and illumos and Solaris count in pages. The peak stays unknown
// while that count is zero, because a running process always has pages resident. kernelSelf reads the memory resident now and the
// descriptors open the way each kernel reports them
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

// peakUnit returns the bytes per unit in the peak getrusage reports: a page on illumos and Solaris, and a kilobyte on AIX and the BSDs
func peakUnit() int64 {
	if runtime.GOOS == "illumos" || runtime.GOOS == "solaris" {
		return int64(unix.Getpagesize())
	}
	return 1024
}
