//go:build !windows

package fsx

import (
	"errors"
	"os"
)

// Elevated reports whether the current process has elevated Windows privileges (always false on non-Windows).
func Elevated() bool {
	return false
}

// TightenFile restricts the regular file at path to owner read and write permissions without following symbolic links.
// Directories, symbolic links, and special files are refused with UnsafeFileError.
func TightenFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|noFollow|nonBlock, 0)
	if err != nil {
		if planted(err) {
			return &UnsafeFileError{Path: path}
		}
		if info, lerr := os.Lstat(path); lerr == nil && !info.Mode().IsRegular() {
			return &UnsafeFileError{Path: path}
		}
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &UnsafeFileError{Path: path}
	}
	return f.Chmod(0o600)
}

// Restrict does nothing here: the permission bits a new file is given with os.Chmod are all the access control it has.
func Restrict(*os.File, os.FileMode) error { return nil }

// Survey inspects a directory tree for Windows ACL repair (unsupported on non-Windows).
func Survey(string, int) (string, []Seen, error) {
	return "", nil, errors.New("ACL inspection is only supported on Windows.")
}

// Give grants the current user full control of path on Windows (no-op on non-Windows).
func Give(string) error {
	return nil
}

// MakeUserDir creates path and any missing parent directories with mode.
func MakeUserDir(path string, mode os.FileMode) error {
	return os.MkdirAll(path, mode)
}

// RepairTree repairs Windows ACLs under root (no-op on non-Windows).
func RepairTree(string) (Repair, error) {
	return Repair{}, nil
}
