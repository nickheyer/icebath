//go:build windows

package security

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Access mask bits for reading, writing, and replacing directory entries, plus ACE inheritance flags.
const (
	readRights  = 0x1 | windows.GENERIC_READ | windows.GENERIC_ALL
	writeRights = 0x2 | 0x4 | 0x40 | windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE
	// replaceRights allows adding or deleting entries in a directory.
	replaceRights = 0x40 | windows.GENERIC_ALL | windows.GENERIC_WRITE | windows.WRITE_DAC | windows.WRITE_OWNER
	// inheritOnly marks ACEs that apply only to child objects.
	inheritOnly = 0x8
)

// broad lists well-known Windows SIDs representing non-owner user groups.
var broad = []struct {
	kind windows.WELL_KNOWN_SID_TYPE
	who  string
}{
	{windows.WinWorldSid, "everyone"},
	{windows.WinAuthenticatedUserSid, "all local users"},
	{windows.WinBuiltinUsersSid, "all local users"},
	{windows.WinBuiltinGuestsSid, "this computer's guests"},
	{windows.WinAnonymousSid, "anonymous network users"},
}

// others inspects the DACL on path for broad read or write access. A nil DACL grants full access to everyone.
func others(path string, info os.FileInfo) (Reach, error) {
	return granted(path, readRights, writeRights)
}

// granted checks whether path's DACL grants read or write rights to any broad group.
func granted(path string, read, write windows.ACCESS_MASK) (Reach, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return Reach{}, err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return Reach{}, err
	}
	if dacl == nil {
		return Reach{Read: true, Write: true, Who: "everyone"}, nil
	}
	var reach Reach
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return Reach{}, err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&inheritOnly != 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		for _, group := range broad {
			if !sid.IsWellKnown(group.kind) {
				continue
			}
			reading, writing := ace.Mask&read != 0, ace.Mask&write != 0
			if (reading || writing) && reach.Who == "" {
				reach.Who = group.who
			}
			reach.Read, reach.Write = reach.Read || reading, reach.Write || writing
		}
	}
	return reach, nil
}

// private sets an explicit ACL restricting path to the owner, Administrators, and SYSTEM.
func private(path string, dir bool) error {
	return fsx.Protect(path, dir, false)
}

// unwritable sets an explicit ACL preserving read/execute access while restricting write access to owner, Administrators, and SYSTEM.
func unwritable(path string, info os.FileInfo) error {
	return fsx.Protect(path, info.IsDir(), true)
}

// owned reports whether the current process user owns path.
func owned(path string) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && owner.Equals(user.User.Sid)
}

// replaceable reports whether broad groups can add or replace entries in dir.
func replaceable(dir string) (bool, error) {
	reach, err := granted(dir, 0, replaceRights)
	return reach.Write, err
}
