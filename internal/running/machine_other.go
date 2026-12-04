//go:build !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package running

import (
	"os"
	"runtime"
	"strings"
)

// Name Linux keeps for this computer in a file, which tells it from another of the same name. Empty where it keeps none. Android keeps
// none, and the folders of an app there are of one device alone, so one name stands for it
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

// Linux names its boot in a file bootID reads
func bootSession() string { return "" }
