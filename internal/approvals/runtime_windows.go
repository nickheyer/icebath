//go:build windows

package approvals

import (
	"errors"
	"os"
)

// Whether a cd can enter the path: a folder, through links, that this process can open, as windows keeps no search permission to ask about
func enterable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.IsDir()
}

// Process group of this process, none on windows, where a kill names processes by id or image alone
func processGroup() int {
	return 0
}

// Session of this process, none on windows
func processSession() int {
	return 0
}

// A path the floor reads is not a regular file, or not a folder
var errKind = errors.New("not a regular file or folder")

// Opens a regular file to read: a path that is no regular file, a named pipe or a device among them, is never opened, and one that is no
// regular file once open is not kept
func openRegular(path string) (*os.File, os.FileInfo, error) {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, nil, errKind
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, errKind
	}
	return f, info, nil
}

// Opens a folder to list, a path that is no folder never opened
func openFolder(path string) (*os.File, error) {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return nil, errKind
	}
	return os.Open(path)
}
