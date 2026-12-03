//go:build !freebsd

package running

import "os"

// What the pids this process sees are of: its pid namespace as Linux names it, empty where the system has one for all its processes
func pidSpace() string {
	space, _ := os.Readlink("/proc/self/ns/pid")
	return space
}
