//go:build windows

package places

import (
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Write access mask bits and the inherit-only ACE flag for Windows DACLs.
const (
	writeRights = 0x2 | 0x4 | 0x40 | windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE
	inheritOnly = 0x8
)

// Well-known Windows SIDs representing broad local or anonymous access groups.
var broad = []struct {
	kind windows.WELL_KNOWN_SID_TYPE
	who  string
}{
	{windows.WinWorldSid, "everyone"},
	{windows.WinAuthenticatedUserSid, "any authenticated user on this computer"},
	{windows.WinBuiltinUsersSid, "any user on this computer"},
	{windows.WinBuiltinGuestsSid, "guest accounts on this computer"},
	{windows.WinAnonymousSid, "anonymous users"},
}

// others checks path's Windows DACL and reports the first broad group granted non-inherited write access.
func others(path string, _ os.FileInfo) (string, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return "", err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return "", err
	}
	if dacl == nil {
		return "everyone", nil
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return "", err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&inheritOnly != 0 || ace.Mask&writeRights == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		for _, group := range broad {
			if sid.IsWellKnown(group.kind) {
				return group.who, nil
			}
		}
	}
	return "", nil
}

// Identity returns a stable volume-serial:file-index identifier for path.
func Identity(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	handle, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x:%x%08x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow), nil
}
