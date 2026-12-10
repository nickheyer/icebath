//go:build !linux && !darwin && !windows

package sqlitex

import "sync/atomic"

// foreignScan fails closed with a single Unsure entry on platforms without open-file enumeration.
func foreignScan(string, func(pid int) bool, *atomic.Bool) []Holder {
	return []Holder{{Unsure: true, Target: "this platform cannot enumerate open files of other processes"}}
}

// Argv returns nil on platforms without process inspection.
func Argv(int) []string { return nil }

// Environ returns nil on platforms without process inspection.
func Environ(int) map[string]string { return nil }

// WorkDir returns an empty string on platforms without process inspection.
func WorkDir(int) string { return "" }

// WriteLocks returns false on platforms without a readable system lock table.
func WriteLocks(string) ([]string, bool) { return nil, false }
