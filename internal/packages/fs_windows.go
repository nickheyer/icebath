package packages

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// appExecLink is the reparse tag of an app execution alias (IO_REPARSE_TAG_APPEXECLINK in winnt.h).
const appExecLink = 0x8000001B

// reparseTag returns the reparse tag of the link at path itself, or 0 for anything that is not a reparse point.
func reparseTag(path string) uint32 {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0
	}
	h, err := windows.CreateFile(p, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var info struct{ attributes, tag uint32 }
	if err := windows.GetFileInformationByHandleEx(h, windows.FileAttributeTagInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return 0
	}
	if info.attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		return 0
	}
	return info.tag
}

// junction reports whether path is a Windows mount-point reparse junction.
func junction(path string) bool {
	return reparseTag(path) == windows.IO_REPARSE_TAG_MOUNT_POINT
}

// AliasPresent reports whether path is an app execution alias: a link only the activation machinery follows, so an ordinary file
// placed there is not one and would run without its package's identity.
func AliasPresent(path string) bool {
	return reparseTag(path) == appExecLink
}
