//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package running

import (
	"os"
	"runtime"
	"strings"
)

// machineID returns the Linux machine ID, or "android" on Android where app storage is device-local.
func machineID() string {
	for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) != "" {
			return strings.TrimSpace(string(data))
		}
	}
	if runtime.GOOS == "android" {
		return "android"
	}
	return ""
}

// bootSession returns empty on Linux because bootID reads /proc/sys/kernel/random/boot_id directly.
func bootSession() string { return "" }
