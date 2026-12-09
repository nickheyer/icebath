//go:build windows

package fsx

import (
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

// mountKind asks the system for the file system of the folder's volume, a drive letter or the share of a path by its UNC name, in lower
// case. A network share whose file system names none of VMKinds or NetworkKinds, as one the server keeps on NTFS, is RemoteKind. Empty when
// the system can't answer for the volume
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
