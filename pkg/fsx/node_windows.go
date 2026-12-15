//go:build windows

package fsx

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// basicInfo is the FILE_BASIC_INFO block GetFileInformationByHandleEx fills: four FILETIME values and the attributes.
type basicInfo struct {
	created, accessed, written, changed int64
	attributes                          uint32
	_                                   uint32
}

// Inspect reads metadata for path without following a trailing link or junction. Link count,
// identity, and change time are queried from an open handle on the entry (falling back to zero
// values from Lstat if opening fails). Because Windows allows programs to set change timestamps,
// Fixed remains false.
func Inspect(path string) (Node, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Node{}, err
	}
	n := Node{Mode: info.Mode(), Size: info.Size(), Written: info.ModTime().UnixNano()}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return n, nil
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return n, nil
	}
	defer windows.CloseHandle(h)
	var by windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &by) == nil {
		n.Links = uint64(by.NumberOfLinks)
		n.Device = uint64(by.VolumeSerialNumber)
		n.Inode = uint64(by.FileIndexHigh)<<32 | uint64(by.FileIndexLow)
	}
	var basic basicInfo
	if windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))) == nil {
		stamp := windows.Filetime{LowDateTime: uint32(basic.changed), HighDateTime: uint32(basic.changed >> 32)}
		n.Changed = stamp.Nanoseconds()
	}
	return n, nil
}
