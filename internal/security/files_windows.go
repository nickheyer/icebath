//go:build windows

package security

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Rights of an entry that read the file or list the folder, and those that change it or what is in it
const (
	readRights  = 0x1 | windows.GENERIC_READ | windows.GENERIC_ALL
	writeRights = 0x2 | 0x4 | 0x40 | windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE
	// Rights of a folder that let others take the entries of the folder away and put others in their place
	replaceRights = 0x40 | windows.GENERIC_ALL | windows.GENERIC_WRITE | windows.WRITE_DAC | windows.WRITE_OWNER
	// Flag of an entry that only the files and folders inside are given, not the folder it is on
	inheritOnly = 0x8
)

// Groups whose members are anyone who uses this computer, by what a person calls them
var broad = []struct {
	kind windows.WELL_KNOWN_SID_TYPE
	who  string
}{
	{windows.WinWorldSid, "everyone"},
	{windows.WinAuthenticatedUserSid, "every user of this computer"},
	{windows.WinBuiltinUsersSid, "every user of this computer"},
	{windows.WinBuiltinGuestsSid, "the guests of this computer"},
	{windows.WinAnonymousSid, "anyone who reaches this computer"},
}

// What the entries of the access list of the file or folder grant groups whose members are anyone who uses this computer; everyone may do
// anything with one that has no list at all
func others(path string, info os.FileInfo) (Reach, error) {
	return granted(path, readRights, writeRights)
}

// What the access list of the path grants the broad groups, of the rights that read and of those that write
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

// Gives the file or folder an access list of its own, inheriting nothing: its owner, the administrators and the system may do anything
// with it, nobody else anything, and for a folder what is inside it the same; written by the one writer of access lists, pkg/fsx
func private(path string, dir bool) error {
	return fsx.Protect(path, dir, false)
}

// Gives the file or folder an access list of its own, inheriting nothing: its owner, the administrators and the system may do anything with
// it, every user of this computer may still read and run it
func unwritable(path string, info os.FileInfo) error {
	return fsx.Protect(path, info.IsDir(), true)
}

// Whether the user icebath runs as owns the file or folder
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

// Whether the access list of the folder lets anyone who uses this computer take its entries away or put others in their place
func replaceable(dir string) (bool, error) {
	reach, err := granted(dir, 0, replaceRights)
	return reach.Write, err
}
