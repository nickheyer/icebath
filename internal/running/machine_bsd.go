//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package running

import "golang.org/x/sys/unix"

// Name the system gives this computer, which tells it from another of the same name; empty where it gives none
func machineID() string {
	for _, name := range []string{"kern.hostuuid", "kern.uuid", "hw.uuid"} {
		if id, err := unix.Sysctl(name); err == nil && id != "" {
			return id
		}
	}
	return ""
}

// Name the system gives this boot, as macOS does; empty where it gives none
func bootSession() string {
	id, _ := unix.Sysctl("kern.bootsessionuuid")
	return id
}
