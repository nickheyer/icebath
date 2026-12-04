//go:build linux || darwin

package server

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// Files this process may hold open at once and the most it may raise that to, -1 for no bound or where the system says nothing
func openFiles() (int64, int64) {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		return -1, -1
	}
	return bound(limit.Cur), bound(limit.Max)
}

// A bound of the system as a count, -1 for none, which each system writes as the largest number it holds
func bound(n uint64) int64 {
	if n > 1<<62 {
		return -1
	}
	return int64(n)
}

// Raises the files this process may hold open to the target: the most first with it where the process may, as root may, otherwise as far as
// the most allows. What the bounds are once it is done, and why the target was not reached, empty when it was
func raiseFiles(target int64) (int64, int64, string) {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		return -1, -1, fmt.Sprintf("The system did not say how many files icebath may hold open, so Open files was not applied: %v.", err)
	}
	want := uint64(target)
	if limit.Cur >= want {
		return bound(limit.Cur), bound(limit.Max), ""
	}
	if limit.Max < want && unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: want, Max: want}) == nil {
		return target, target, ""
	}
	soft := min(want, limit.Max)
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: soft, Max: limit.Max}); err != nil {
		return bound(limit.Cur), bound(limit.Max), fmt.Sprintf("The system refused an open file limit of %d for icebath, so its limit is %d: %v.",
			soft, limit.Cur, err)
	}
	if soft < want {
		return int64(soft), bound(limit.Max), fmt.Sprintf("This user may hold at most %d files open, under the %d Open files asks for.",
			soft, target)
	}
	return int64(soft), bound(limit.Max), ""
}
