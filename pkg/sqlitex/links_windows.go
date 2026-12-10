//go:build windows

package sqlitex

import (
	"io/fs"
	"unsafe"

	"golang.org/x/sys/windows"
)

// nameSurrogate is the Windows reparse tag bit identifying name-surrogate reparse points (symlinks, junctions, WSL links).
const nameSurrogate = 0x20000000

// attributeTag mirrors Win32 FILE_ATTRIBUTE_TAG_INFO.
type attributeTag struct {
	Attributes uint32
	ReparseTag uint32
}

// basicInfo mirrors Win32 FILE_BASIC_INFO padded to 8 bytes; zero timestamps leave file times unchanged.
type basicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	Attributes     uint32
	_              uint32
}

// owners returns trusted owner SIDs for the current process: the user SID and, if the user is a member, the Administrators SID.
func owners() []string {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return nil
	}
	trusted := []string{user.User.Sid.String()}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return trusted
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return trusted
	}
	for _, group := range groups.AllGroups() {
		if group.Sid.Equals(admins) {
			return append(trusted, admins.String())
		}
	}
	return trusted
}

// ownerAt returns the owner SID string for path (opening the reparse point itself if link is true), or empty if unavailable.
func ownerAt(path string, link bool) string {
	flags := uint32(0)
	if link {
		flags = windows.FILE_FLAG_OPEN_REPARSE_POINT
	}
	h, err := openEntry(path, windows.READ_CONTROL, flags)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return ""
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return ""
	}
	return owner.String()
}

// chmodPinned delegates to chmodNoFollow, which validates and updates attributes via a single handle.
func chmodPinned(path string, mode fs.FileMode) error {
	return chmodNoFollow(path, mode)
}

// chmodNoFollow toggles the read-only attribute on path via a reparse-point handle without following symlinks or disturbing SQLite handle locks.
func chmodNoFollow(path string, mode fs.FileMode) error {
	h, err := openEntry(path, windows.FILE_READ_ATTRIBUTES|windows.FILE_WRITE_ATTRIBUTES, windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if err != nil {
		return &fs.PathError{Op: "chmod", Path: path, Err: err}
	}
	defer windows.CloseHandle(h)
	if kind, _ := windows.GetFileType(h); kind != windows.FILE_TYPE_DISK {
		return nil
	}
	var tag attributeTag
	size := uint32(unsafe.Sizeof(tag))
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&tag)), size); err != nil {
		return &fs.PathError{Op: "chmod", Path: path, Err: err}
	}
	switch {
	case tag.Attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 && tag.ReparseTag&nameSurrogate != 0:
		return &Planted{Path: path}
	case tag.Attributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0:
		return nil
	}
	attributes := tag.Attributes
	if mode&0o200 != 0 {
		attributes &^= windows.FILE_ATTRIBUTE_READONLY
	} else {
		attributes |= windows.FILE_ATTRIBUTE_READONLY
	}
	if attributes == tag.Attributes {
		return nil
	}
	if attributes == 0 {
		// Zero attributes in FILE_BASIC_INFO leave attributes unchanged; FILE_ATTRIBUTE_NORMAL clears them.
		attributes = windows.FILE_ATTRIBUTE_NORMAL
	}
	info := basicInfo{Attributes: attributes}
	size = uint32(unsafe.Sizeof(info))
	if err := windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), size); err != nil {
		return &fs.PathError{Op: "chmod", Path: path, Err: err}
	}
	return nil
}

// openEntry opens path with full sharing (read/write/delete) so it never blocks SQLite or renames.
// Pass FILE_FLAG_OPEN_REPARSE_POINT in flags to open a symlink directly.
func openEntry(path string, access, flags uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
}
