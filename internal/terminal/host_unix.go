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

// Name of the system icebath runs on with its version: WSL, macOS with its version, otherwise the kernel and its release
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

// Name and release of the kernel of this computer, empty when it can't be told
func Kernel() (system, release string) {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return "", ""
	}
	return unix.ByteSliceToString(name.Sysname[:]), unix.ByteSliceToString(name.Release[:])
}

// Whether icebath runs inside WSL
func InWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	data, err := os.ReadFile("/proc/version")
	return err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft")
}
