//go:build linux

package fsx

import "os"

// mountKind reads the kind of file system of the folder in the mount table of this process. Empty when the table can't be read
func mountKind(folder string) string {
	table, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	return MountKindIn(string(table), folder)
}
