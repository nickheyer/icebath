//go:build windows

package sqlitex

import (
	"io/fs"
	"unsafe"

	"golang.org/x/sys/windows"
)

// nameSurrogate is the reparse tag bit that IsReparseTagNameSurrogate tests. It marks a reparse point that leads to another name, such as a
// symbolic link, a junction or a link that WSL made. Other reparse points, such as cloud files that download on demand, are the file itself
const nameSurrogate = 0x20000000

// attributeTag mirrors FILE_ATTRIBUTE_TAG_INFO
type attributeTag struct {
	Attributes uint32
	ReparseTag uint32
}

// basicInfo mirrors FILE_BASIC_INFO, padded to eight bytes like the Windows headers lay it out. Zero times leave the file times unchanged
type basicInfo struct {
	CreationTime   int64
	LastAccessTime int64
	LastWriteTime  int64
	ChangeTime     int64
	Attributes     uint32
	_              uint32
}

// owners returns the security identifiers, in string form, that the user's own files may have as owner: the user that runs this process,
// and the Administrators group when that user is a member, enabled or not. Creating a symbolic link on Windows needs elevated rights
// unless developer mode is on, and Windows gives the files that an elevated administrator creates to the Administrators group, so the
// user's own links usually belong to that group. owners returns nil when the process token cannot be read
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

// ownerAt returns the security identifier, in string form, that owns the link at path when link is true, and the file that the path
// leads to otherwise. It returns an empty string when that entry cannot be opened, for example a missing link target, or when Windows
// does not report an owner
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

// chmodPinned changes the mode through chmodNoFollow, which checks the entry through the same handle that changes it, so Windows does not
// need a separate check first
func chmodPinned(path string, mode fs.FileMode) error {
	return chmodNoFollow(path, mode)
}

// chmodNoFollow changes the read-only attribute through a handle on the entry itself, so the change never reaches a link target and never
// resolves the path again. A link at path returns a *Planted error. A Windows lock belongs to the handle that took it, so closing this
// handle leaves every SQLite lock in place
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
		// Zero attributes in FILE_BASIC_INFO leave the attributes unchanged, and FILE_ATTRIBUTE_NORMAL clears them
		attributes = windows.FILE_ATTRIBUTE_NORMAL
	}
	info := basicInfo{Attributes: attributes}
	size = uint32(unsafe.Sizeof(info))
	if err := windows.SetFileInformationByHandle(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&info)), size); err != nil {
		return &fs.PathError{Op: "chmod", Path: path, Err: err}
	}
	return nil
}

// openEntry opens the entry at path for the access rights and shares it in every way, so the handle never blocks SQLite or a rename.
// FILE_FLAG_OPEN_REPARSE_POINT in flags opens a link itself instead of its target
func openEntry(path string, access, flags uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|flags, 0)
}
