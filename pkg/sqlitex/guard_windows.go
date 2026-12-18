//go:build windows

package sqlitex

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// Byte ranges locked by SQLite on Windows, matching the Unix offsets.
const (
	// pendingByte is the reserved SQLite lock-page offset.
	pendingByte = 0x40000000
	// sharedFirst and sharedSize define the byte range SQLite connections lock shared. Closing WAL connections must lock it exclusively.
	sharedFirst = pendingByte + 2
	sharedSize  = 510
	// shmDeadMan is the shared-memory byte offset SQLite uses to detect active WAL clients.
	shmDeadMan = 128
)

// guardTarget pairs a SQLite file suffix (empty when targeting the main database) with the byte span to lock.
type guardTarget struct {
	suffix string
	span   guardSpan
}

// Guard targets for Windows: the main database shared range and the SHM dead-man byte.
var (
	guardDatabase = guardTarget{span: guardSpan{start: sharedFirst, length: sharedSize}}
	guardMemory   = guardTarget{suffix: "-shm", span: guardSpan{start: shmDeadMan, length: 1}}
)

// guardHandles stores the dedicated guard handles per file, protected by guarding.Mutex. The map is made on the first guard kept.
var guardHandles map[guardFile]windows.Handle

// Guarded reports whether WAL guard locking is supported on Windows via LockFileEx.
func Guarded() bool { return true }

// OwnDescriptors returns false because Windows does not expose an enumerable process descriptor table.
func OwnDescriptors() ([]Descriptor, bool) { return nil, false }

// guardTargets returns the main database and SHM guard targets.
func guardTargets() []guardTarget { return []guardTarget{guardDatabase, guardMemory} }

// guardFstat returns the volume serial and file index for handle fd, or false if invalid.
func guardFstat(fd int) (guardFile, bool) {
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(fd), &info) != nil {
		return guardFile{}, false
	}
	return guardFile{dev: uint64(info.VolumeSerialNumber), ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, true
}

// guardWAL reports whether header indicates WAL mode (SQLite format version 2 for both read and write).
func guardWAL(header []byte) bool {
	return len(header) >= 20 && string(header[:16]) == "SQLite format 3\x00" && header[18] == 2 && header[19] == 2
}

// guardLock opens dedicated shared handles and locks the database shared range and SHM dead-man byte for WAL-mode databases.
func guardLock(path string) (map[guardFile]guardSpan, error) {
	locked := map[guardFile]guardSpan{}
	h, file, err := guardOpen(path)
	if err != nil {
		return locked, guardMissing(path, err)
	}
	if !guardLogged(h) {
		windows.CloseHandle(h)
		return locked, nil
	}
	var failed []error
	for _, target := range guardTargets() {
		if target.suffix != "" {
			if h, file, err = guardOpen(path + target.suffix); err != nil {
				failed = append(failed, guardMissing(path+target.suffix, err))
				continue
			}
		}
		took, refused := guardKeep(h, file, target.span)
		if refused != nil {
			failed = append(failed, fmt.Errorf("Failed to acquire guard lock on %s: %w.", path+target.suffix, refused))
		}
		if took {
			locked[file] = target.span
		}
	}
	return locked, errors.Join(failed...)
}

// guardUnlock unlocks and closes the guard handle for each released file.
func guardUnlock(files map[guardFile]guardSpan) error {
	var failed []error
	for file, span := range files {
		h, kept := guardHandles[file]
		if !kept {
			continue
		}
		delete(guardHandles, file)
		if err := windows.UnlockFileEx(h, 0, uint32(span.length), 0, guardOverlapped(span.start)); err != nil {
			failed = append(failed, fmt.Errorf("Failed to unlock guard handle: %w.", err))
		}
		if err := windows.CloseHandle(h); err != nil {
			failed = append(failed, fmt.Errorf("Failed to close guard handle: %w.", err))
		}
	}
	return errors.Join(failed...)
}

// guardOpen opens path for reading with full sharing (read/write/delete) and returns its handle and identity.
func guardOpen(path string) (windows.Handle, guardFile, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, guardFile{}, err
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	h, err := windows.CreateFile(name, windows.GENERIC_READ, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return 0, guardFile{}, err
	}
	file, ok := guardFstat(int(h))
	if !ok {
		windows.CloseHandle(h)
		return 0, guardFile{}, fmt.Errorf("Windows could not identify file %s.", path)
	}
	return h, file, nil
}

// guardMissing returns nil for missing files and wraps other open errors.
func guardMissing(path string, err error) error {
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	return fmt.Errorf("Failed to open %s for WAL guard: %w.", path, err)
}

// guardLogged reports whether the database behind handle h uses WAL mode.
func guardLogged(h windows.Handle) bool {
	header := make([]byte, 20)
	var read uint32
	if windows.ReadFile(h, header, &read, guardOverlapped(0)) != nil {
		return false
	}
	return guardWAL(header[:read])
}

// guardKeep acquires a shared lock on span via h and stores h in guardHandles, closing h if already guarded or contended.
func guardKeep(h windows.Handle, file guardFile, span guardSpan) (bool, error) {
	if _, kept := guardHandles[file]; kept {
		windows.CloseHandle(h)
		return true, nil
	}
	err := windows.LockFileEx(h, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, uint32(span.length), 0, guardOverlapped(span.start))
	if err != nil {
		windows.CloseHandle(h)
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return false, nil
		}
		return false, err
	}
	if guardHandles == nil {
		guardHandles = map[guardFile]windows.Handle{}
	}
	guardHandles[file] = h
	return true, nil
}

// guardOverlapped returns an Overlapped struct positioned at offset for synchronous I/O and locking.
func guardOverlapped(offset int64) *windows.Overlapped {
	return &windows.Overlapped{Offset: uint32(offset), OffsetHigh: uint32(offset >> 32)}
}
