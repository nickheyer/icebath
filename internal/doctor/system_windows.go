//go:build windows

package doctor

import (
	"context"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Heading of the checks of what this operating system asks of icebath
const platformTitle = "Windows"

// Kind of the file system of the path where databases are not safe, as a finding says it, empty for one of this computer: a share of the
// network, by its path or the drive it is mapped to
func Shared(path string) string {
	if strings.HasPrefix(path, `\\`) {
		return "network (a share of Windows)"
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ""
	}
	root := make([]uint16, windows.MAX_PATH+1)
	if windows.GetVolumePathName(name, &root[0], uint32(len(root))) != nil {
		return ""
	}
	if windows.GetDriveType(&root[0]) == windows.DRIVE_REMOTE {
		return "network (a mapped drive)"
	}
	return ""
}

// The containers of Windows hold no icebath folder of their own that the doctor tells apart
func layered(string) bool {
	return false
}

// Whether Windows takes paths longer than 260 characters, which the folders of programs, skills and sessions run past
func platform(context.Context, *config.Config) ([]Finding, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\FileSystem`, registry.QUERY_VALUE)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	enabled, _, err := key.GetIntegerValue("LongPathsEnabled")
	if err == nil && enabled == 1 {
		return []Finding{{Status: Good, Text: "Windows takes long paths"}}, nil
	}
	return []Finding{{Status: Warn, Text: "Windows refuses paths longer than 260 characters", Key: "long-paths",
		Fix: "In a PowerShell run as administrator: New-ItemProperty -Path HKLM:\\SYSTEM\\CurrentControlSet\\Control\\FileSystem -Name " +
			"LongPathsEnabled -Value 1 -PropertyType DWORD -Force, then sign out and in again. Deeply nested program and skill folders fail " +
			"until then."}}, nil
}
