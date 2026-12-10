//go:build windows

package approvals

import (
	"errors"
	"os"
)

// enterable reports whether path resolves to an existing directory that this process can open.
func enterable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.IsDir()
}

// processGroup returns 0 on Windows (process groups are not used for kill targeting).
func processGroup() int {
	return 0
}

// processSession returns 0 on Windows.
func processSession() int {
	return 0
}

// errKind indicates a path is neither a regular file nor a directory.
var errKind = errors.New("not a regular file or folder")

// openRegular opens a regular file after rejecting non-regular files such as named pipes and devices.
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

// openFolder opens a directory after verifying the path is a directory.
func openFolder(path string) (*os.File, error) {
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return nil, errKind
	}
	return os.Open(path)
}
