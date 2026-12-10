//go:build !freebsd

package running

import "os"

// pidSpace returns this process's PID namespace symlink target, or empty on platforms without PID namespaces.
func pidSpace() string {
	space, _ := os.Readlink("/proc/self/ns/pid")
	return space
}
