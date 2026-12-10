//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package running

import "golang.org/x/sys/unix"

// machineID returns the OS-provided machine identifier to distinguish hosts with identical hostnames, or empty if unavailable.
func machineID() string {
	for _, name := range []string{"kern.hostuuid", "kern.uuid", "hw.uuid"} {
		if id, err := unix.Sysctl(name); err == nil && id != "" {
			return id
		}
	}
	return ""
}

// bootSession returns the OS boot UUID (such as on macOS), or empty if unavailable.
func bootSession() string {
	id, _ := unix.Sysctl("kern.bootsessionuuid")
	return id
}
