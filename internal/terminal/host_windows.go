//go:build windows

package terminal

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// Host returns the Windows OS name and build version (Windows 11 from build 22000).
func Host() string {
	v := windows.RtlGetVersion()
	version := fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
	switch {
	case v.MajorVersion == 10 && v.BuildNumber >= 22000:
		version = fmt.Sprintf("11, build %d", v.BuildNumber)
	case v.MajorVersion == 10:
		version = fmt.Sprintf("10, build %d", v.BuildNumber)
	}
	return "Windows (" + version + ")"
}

// Kernel returns "Windows NT" and the OS version string.
func Kernel() (system, release string) {
	v := windows.RtlGetVersion()
	return "Windows NT", fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
}

// InWSL always returns false on native Windows.
func InWSL() bool {
	return false
}
