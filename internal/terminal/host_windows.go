//go:build windows

package terminal

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// Name of the system icebath runs on with its Windows version, 11 from build 22000 on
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

// Name and release of the kernel of this computer
func Kernel() (system, release string) {
	v := windows.RtlGetVersion()
	return "Windows NT", fmt.Sprintf("%d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
}

// Windows itself is no WSL
func InWSL() bool {
	return false
}
