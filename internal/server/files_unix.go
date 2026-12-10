//go:build linux || darwin

package server

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// openFiles returns the current soft and hard RLIMIT_NOFILE limits, or -1 for unlimited or unavailable.
func openFiles() (int64, int64) {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		return -1, -1
	}
	return bound(limit.Cur), bound(limit.Max)
}

// bound converts an rlimit value to int64, returning -1 for platform infinity sentinels.
func bound(n uint64) int64 {
	if n > 1<<62 {
		return -1
	}
	return int64(n)
}

// raiseFiles raises the open-file soft limit toward target, raising the hard limit first if permitted.
// It returns the resulting soft and hard limits and an explanatory message if target could not be met.
func raiseFiles(target int64) (int64, int64, string) {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		return -1, -1, fmt.Sprintf("Could not read open file limit, so Open files was not applied: %v.", err)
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
		return bound(limit.Cur), bound(limit.Max), fmt.Sprintf("Failed to set open file limit to %d (current limit %d): %v.",
			soft, limit.Cur, err)
	}
	if soft < want {
		return int64(soft), bound(limit.Max), fmt.Sprintf("System hard limit caps open files at %d, below the %d requested by Open files.",
			soft, target)
	}
	return int64(soft), bound(limit.Max), ""
}
