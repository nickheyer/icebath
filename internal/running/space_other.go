//go:build !freebsd

package running

import "os"

// pidSpace returns this process's pid namespace from /proc/self/ns/pid, or an empty string on systems with a single namespace for all
// processes.
func pidSpace() string {
	space, _ := os.Readlink("/proc/self/ns/pid")
	return space
}
