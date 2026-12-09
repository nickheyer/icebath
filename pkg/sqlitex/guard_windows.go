//go:build windows

package sqlitex

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// Byte ranges SQLite's Windows file layer locks, at the same offsets its unix file layer uses
const (
	// pendingByte is where the lock page starts: a page in the database file that SQLite reserves for locks and never writes
	pendingByte = 0x40000000
	// sharedFirst and sharedSize span the range every connection reading the database locks shared. A connection that ends the write-ahead
	// log when it closes must first lock this whole range alone
	sharedFirst = pendingByte + 2
	sharedSize  = 510
	// shmDeadMan is the byte in the shared memory file that every process using the log keeps locked shared. A process that locks it
	// alone is the first process there and clears the file
	shmDeadMan = 128
)

// guardTarget is one file the guard locks for a database, written as the suffix SQLite adds to the database path, and its byte range
type guardTarget struct {
	suffix string
	span   guardSpan
}

// The two targets: the shared range in the database file, and the dead-man byte in its shared memory
var (
	guardDatabase = guardTarget{span: guardSpan{start: sharedFirst, length: sharedSize}}
	guardMemory   = guardTarget{suffix: "-shm", span: guardSpan{start: shmDeadMan, length: 1}}
)

// guardHandles keeps, by file, the handle this process opened and locked for the guard. Windows ties a lock to the handle that took it,
// so the guard locks through a handle it opens itself, and closing any other handle leaves that lock in place. Only Hold and Release use
// the map, under the guarding mutex
var guardHandles = map[guardFile]windows.Handle{}

// Guarded reports whether the guard can lock on this system, which Windows always allows through LockFileEx
func Guarded() bool { return true }

// OwnDescriptors reports false: Windows gives a process handles instead of descriptors and has no table this process can list
func OwnDescriptors() ([]Descriptor, bool) { return nil, false }

// guardTargets lists the files to lock: the database and its shared memory. Each lock covers its own byte range only, the way SQLite
// locks them
func guardTargets() []guardTarget { return []guardTarget{guardDatabase, guardMemory} }

// guardFstat identifies the file a handle refers to, with the handle passed as an int. False when the handle is closed
func guardFstat(fd int) (guardFile, bool) {
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(fd), &info) != nil {
		return guardFile{}, false
	}
	return guardFile{dev: uint64(info.VolumeSerialNumber), ino: uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)}, true
}

// guardWAL reports whether a database header marks a file that runs a write-ahead log. SQLite writes 2 as the read and the write version
// in the header of such a file
func guardWAL(header []byte) bool {
	return len(header) >= 20 && string(header[:16]) == "SQLite format 3\x00" && header[18] == 2 && header[19] == 2
}

// guardLock locks the shared range in the database at path and the dead-man byte in its shared memory through handles the guard opens
// itself, beside the handles SQLite has open. A file this process guards already keeps its one handle. A database that keeps a rollback
// journal, or that is not there, is left unlocked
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
			failed = append(failed, fmt.Errorf("The file %s could not be locked for the guard: %w.", path+target.suffix, refused))
		}
		if took {
			locked[file] = target.span
		}
	}
	return locked, errors.Join(failed...)
}

// guardUnlock unlocks and closes the handle the guard keeps for each file, once no handle in this process guards the file. SQLite's own
// locks live on its own handles, which nothing outside SQLite can drop, so they do not need a second lock
func guardUnlock(files map[guardFile]guardSpan) error {
	var failed []error
	for file, span := range files {
		h, kept := guardHandles[file]
		if !kept {
			continue
		}
		delete(guardHandles, file)
		if err := windows.UnlockFileEx(h, 0, uint32(span.length), 0, guardOverlapped(span.start)); err != nil {
			failed = append(failed, fmt.Errorf("The guard lock could not be given up: %w.", err))
		}
		if err := windows.CloseHandle(h); err != nil {
			failed = append(failed, fmt.Errorf("The guard handle could not be closed: %w.", err))
		}
	}
	return errors.Join(failed...)
}

// guardOpen opens the file at path for reading and identifies it. The handle shares reading, writing and deleting, so it refuses nothing
// that SQLite or another process does with the file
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
		return 0, guardFile{}, fmt.Errorf("Windows could not identify the file %s.", path)
	}
	return h, file, nil
}

// guardMissing returns nil when the file is not there, because the guard skips a missing file, and otherwise explains why the file could
// not be opened
func guardMissing(path string, err error) error {
	if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		return nil
	}
	return fmt.Errorf("The file %s could not be opened for the guard: %w.", path, err)
}

// guardLogged reports whether the database runs a write-ahead log, read from its header through the guard handle
func guardLogged(h windows.Handle) bool {
	header := make([]byte, 20)
	var read uint32
	if windows.ReadFile(h, header, &read, guardOverlapped(0)) != nil {
		return false
	}
	return guardWAL(header[:read])
}

// guardKeep locks the span shared through h and keeps h for the file. It closes h instead when the file already has a kept handle, which
// has the lock, and when another handle has the range for writing, which it reports as false without an error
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
	guardHandles[file] = h
	return true, nil
}

// guardOverlapped returns the Overlapped that points a lock or a read at offset. The guard opens only synchronous handles, so every call
// finishes before it returns
func guardOverlapped(offset int64) *windows.Overlapped {
	return &windows.Overlapped{Offset: uint32(offset), OffsetHigh: uint32(offset >> 32)}
}
