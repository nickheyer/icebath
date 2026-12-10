//go:build linux

package fsx

import "os"

// mountKind returns the lowercase filesystem type for folder from /proc/self/mountinfo, or empty if unreadable.
func mountKind(folder string) string {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	return MountKindIn(string(table), folder)
}
