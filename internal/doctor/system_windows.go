//go:build windows

package doctor

import (
	"context"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// platformTitle returns the section heading for Windows-specific checks.
func platformTitle() string { return "Windows" }

// volumeID returns a stable identifier for the volume hosting path.
func volumeID(path string) string {
	resolved := fsx.Resolved(path)
	name, err := windows.UTF16PtrFromString(resolved)
	if err != nil {
		return ""
	}
	root := make([]uint16, windows.MAX_PATH+1)
	if windows.GetVolumePathName(name, &root[0], uint32(len(root))) != nil {
		return ""
	}
	var serial uint32
	if windows.GetVolumeInformation(&root[0], nil, 0, &serial, nil, nil, nil, 0) == nil && serial != 0 {
		return "vol:" + strconv.FormatUint(uint64(serial), 10)
	}
	mount := strings.ToLower(strings.TrimRight(windows.UTF16ToString(root), `\/`))
	if mount == "" {
		return ""
	}
	return "root:" + mount
}

// Shared returns a description if path is a UNC share or mapped network drive, or "" otherwise.
func Shared(path string) string {
	if strings.HasPrefix(path, `\\`) {
		return "network (Windows share)"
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
		return "network (mapped drive)"
	}
	return ""
}

// layered returns false on Windows.
func layered(string) bool {
	return false
}

// platform checks whether Windows LongPathsEnabled is set in the registry.
func platform(context.Context, *config.Config) ([]Finding, error) {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\FileSystem`, registry.QUERY_VALUE)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	enabled, _, err := key.GetIntegerValue("LongPathsEnabled")
	if err == nil && enabled == 1 {
		return []Finding{{Status: Good, Text: "Windows long paths are enabled"}}, nil
	}
	return []Finding{{Status: Warn, Text: "Windows limits paths to 260 characters", Key: "long-paths",
		Fix: "Run as administrator in PowerShell: New-ItemProperty -Path HKLM:\\SYSTEM\\CurrentControlSet\\Control\\FileSystem -Name " +
			"LongPathsEnabled -Value 1 -PropertyType DWORD -Force, then sign out and back in. Deeply nested program and skill folders " +
			"may fail until then."}}, nil
}
