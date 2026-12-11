//go:build windows

package fsx

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileDeleteChild is FILE_DELETE_CHILD, the right to delete any entry of a folder.
const fileDeleteChild = 0x40

// writeRights are the access mask bits that let a holder create, change or delete entries, or take control of the object.
const writeRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | fileDeleteChild | windows.GENERIC_WRITE | windows.GENERIC_ALL |
	windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE

// broad lists the well-known groups that stand for accounts other than this one and the system's administrators.
var broad = []struct {
	kind windows.WELL_KNOWN_SID_TYPE
	who  string
}{
	{windows.WinWorldSid, "everyone"},
	{windows.WinAuthenticatedUserSid, "any authenticated user on this computer"},
	{windows.WinBuiltinUsersSid, "any user on this computer"},
	{windows.WinInteractiveSid, "anyone signed in at this computer"},
	{windows.WinBuiltinGuestsSid, "guest accounts on this computer"},
	{windows.WinAnonymousSid, "anonymous users"},
}

// Writers reports who besides this account and the system's administrators can change path: the first broad group its access list
// lets write, or everyone when it has no access list. It returns "" when nobody else can.
func Writers(path string) (string, error) {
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
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 ||
			ace.Mask&writeRights == 0 {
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
