package fsx

import "os"

// lockMode is the permission of a new lock file. Windows applies only the read-only attribute from it.
const lockMode = 0o600

// nonBlock is 0 on Windows, where opening a file never waits for a writer.
const nonBlock = 0

// tighten refuses a lock file f opened at path that is not a regular file, before anything is written into it.
func tighten(f *os.File, path string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return &UnsafeLockError{Path: path}
	}
	return nil
}

// planted reports whether opening a lock file failed because a symbolic link sits at its path. Windows opens lock files without
// refusing links, so no open fails for that reason.
func planted(error) bool { return false }

// replaceStale never removes a lock file on Windows: an open that fails there is a sharing violation, which means a live holder.
func replaceStale(_ string, cause error) (bool, error) { return false, cause }

// stillNames reports true on Windows, where a lock file that is open cannot be unlinked, so the path always names the file locked.
func stillNames(*os.File, string) bool { return true }
