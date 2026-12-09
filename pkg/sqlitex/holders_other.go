//go:build !linux && !darwin && !windows

package sqlitex

import "sync/atomic"

// foreignScan is the scan Foreign runs on a system with no way to name the files another process has open: the BSDs, illumos, Solaris,
// AIX and the systems with no processes of their own. It can't prove that nothing holds the database, so it gives one unsure entry
func foreignScan(string, func(pid int) bool, *atomic.Bool) []Holder {
	return []Holder{{Unsure: true, Target: "this system gives no way to list the files other processes have open"}}
}

// Argv returns nil: this system gives no command line of another process that the scan reads
func Argv(int) []string { return nil }

// Environ returns nil: this system gives no environment of another process that the scan reads
func Environ(int) map[string]string { return nil }

// WorkDir returns an empty folder: this system gives no working folder of another process that the scan reads
func WorkDir(int) string { return "" }

// WriteLocks reports false: this system keeps no table of file locks that a process can read
func WriteLocks(string) ([]string, bool) { return nil, false }
