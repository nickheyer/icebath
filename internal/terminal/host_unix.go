//go:build !windows

package terminal

import (
	"os"
	"regexp"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

var productVersion = regexp.MustCompile(`<key>ProductVersion</key>\s*<string>([^<]*)</string>`)

// Host returns the operating system and version (WSL, macOS version, or kernel release).
func Host() string {
	system, release := Kernel()
	switch {
	case InWSL():
		return "WSL (Windows Subsystem for Linux)"
	case runtime.GOOS == "darwin":
		version := release
		if data, err := os.ReadFile("/System/Library/CoreServices/SystemVersion.plist"); err == nil {
			if m := productVersion.FindSubmatch(data); m != nil {
				version = string(m[1])
			}
		}
		return "macOS (" + version + ")"
	}
	return system + " (" + release + ")"
}

// Kernel returns the host kernel name and release, or empty strings on failure.
func Kernel() (system, release string) {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return "", ""
	}
	return unix.ByteSliceToString(name.Sysname[:]), unix.ByteSliceToString(name.Release[:])
}

// InWSL reports whether icebath is running inside Windows Subsystem for Linux.
func InWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	data, err := os.ReadFile("/proc/version")
	return err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft")
}
