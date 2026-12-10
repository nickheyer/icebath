//go:build windows

package fsx

import (
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

// mountKind queries the lowercase filesystem name for folder's volume, returning RemoteKind for network drives unless already in VMKinds or NetworkKinds.
func mountKind(folder string) string {
	volume := filepath.VolumeName(folder)
	if volume == "" {
		return ""
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return ""
	}
	kind := ""
	name := make([]uint16, windows.MAX_PATH+1)
	if windows.GetVolumeInformation(root, nil, 0, nil, nil, nil, &name[0], uint32(len(name))) == nil {
		kind = strings.ToLower(windows.UTF16ToString(name))
	}
	if windows.GetDriveType(root) != windows.DRIVE_REMOTE || slices.Contains(VMKinds, kind) || slices.Contains(NetworkKinds, kind) {
		return kind
	}
	return RemoteKind
}
