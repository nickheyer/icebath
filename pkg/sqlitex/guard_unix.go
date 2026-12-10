//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package sqlitex

import (
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/unix"
)

const (
	// pendingByte is the reserved SQLite lock-page offset.
	pendingByte = 0x40000000
	// sharedFirst and sharedSize define the byte range SQLite connections lock shared. Closing WAL connections must lock it exclusively.
	sharedFirst = pendingByte + 2
	sharedSize  = 510
	// guardBatch is the number of descriptors checked per poll call when probing.
	guardBatch = 1024
	// guardCeiling caps descriptor probing when RLIMIT_NOFILE is higher.
	guardCeiling = 1 << 20
)

// guardTarget pairs a SQLite file suffix (empty when targeting the main database) with the byte span to lock.
type guardTarget struct {
	suffix string
	span   guardSpan
}

// guardDatabase is the shared-lock range in the main database file.
var guardDatabase = guardTarget{span: guardSpan{start: sharedFirst, length: sharedSize}}

// OwnDescriptors enumerates open file descriptors in this process with their device and inode numbers without opening or closing files.
// Returns false if open descriptors cannot be enumerated on this system.
func OwnDescriptors() ([]Descriptor, bool) {
	numbers, ok := ownNumbers()
	if !ok {
		return nil, false
	}
	out := make([]Descriptor, 0, len(numbers))
	for _, fd := range numbers {
		if file, ok := guardFstat(fd); ok {
			out = append(out, Descriptor{FD: fd, Dev: file.dev, Ino: file.ino})
		}
	}
	return out, true
}

// guardProbed discovers open descriptors up to min(RLIMIT_NOFILE, guardCeiling) via poll without modifying descriptor state.
func guardProbed() ([]int, bool) {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		return nil, false
	}
	top := int(min(uint64(limit.Cur), guardCeiling))
	if top <= 0 {
		return nil, true
	}
	size := min(guardBatch, top)
	batch := make([]unix.PollFd, 0, size)
	var out []int
	for first := 0; first < top; first += size {
		batch = batch[:0]
		for fd := first; fd < min(first+size, top); fd++ {
			batch = append(batch, unix.PollFd{Fd: int32(fd)})
		}
		_, err := unix.Poll(batch, 0)
		for errors.Is(err, unix.EINTR) {
			_, err = unix.Poll(batch, 0)
		}
		if err != nil {
			return nil, false
		}
		for _, polled := range batch {
			if polled.Revents&unix.POLLNVAL == 0 {
				out = append(out, int(polled.Fd))
			}
		}
	}
	return out, true
}

// guardStat returns the device and inode numbers for path (following symlinks), or false on error.
func guardStat(path string) (guardFile, bool) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil {
		return guardFile{}, false
	}
	return guardFile{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}

// guardFstat returns the device and inode numbers for fd, or false if fd is invalid.
func guardFstat(fd int) (guardFile, bool) {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	if err != nil {
		return guardFile{}, false
	}
	return guardFile{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}

// on reports whether d refers to file.
func (d Descriptor) on(file guardFile) bool { return d.Dev == file.dev && d.Ino == file.ino }

// guardStill reports whether fd currently refers to file.
func guardStill(fd int, file guardFile) bool {
	now, ok := guardFstat(fd)
	return ok && now == file
}

// guardMatching returns descriptor numbers from own that still refer to file, skipping reused descriptors.
func guardMatching(own []Descriptor, file guardFile) []int {
	var out []int
	for _, d := range own {
		if d.on(file) && guardStill(d.FD, file) {
			out = append(out, d.FD)
		}
	}
	return out
}

// guardWAL reports whether header indicates WAL mode (SQLite format version 2 for both read and write).
func guardWAL(header []byte) bool {
	return len(header) >= 20 && string(header[:16]) == "SQLite format 3\x00" && header[18] == 2 && header[19] == 2
}

// guardLogged checks whether database uses WAL mode by reading its header via an already-open descriptor.
func guardLogged(own []Descriptor, database guardFile) bool {
	header := make([]byte, 20)
	for _, fd := range guardMatching(own, database) {
		n, err := unix.Pread(fd, header, 0)
		for errors.Is(err, unix.EINTR) {
			n, err = unix.Pread(fd, header, 0)
		}
		if err == nil {
			return guardWAL(header[:n])
		}
	}
	return false
}

// guardLock acquires guard locks on all open descriptors for the WAL-mode database at path and its targets.
func guardLock(path string) (map[guardFile]guardSpan, error) {
	locked := map[guardFile]guardSpan{}
	database, ok := guardStat(path)
	if !ok {
		return locked, nil
	}
	own, ok := OwnDescriptors()
	if !ok {
		return locked, fmt.Errorf("Cannot enumerate open descriptors in this process, so the WAL guard for %s is inactive.", path)
	}
	if !guardLogged(own, database) {
		return locked, nil
	}
	var failed []error
	for _, target := range guardTargets() {
		file := database
		if target.suffix != "" {
			if file, ok = guardStat(path + target.suffix); !ok {
				continue
			}
		}
		for _, fd := range guardMatching(own, file) {
			took, err := guardTake(fd, target.span)
			if err != nil {
				failed = append(failed, fmt.Errorf("Failed to lock descriptor %d on %s: %w.", fd, path+target.suffix, err))
				continue
			}
			if took {
				locked[file] = target.span
			}
		}
	}
	return locked, errors.Join(failed...)
}

// guardUnlock restores SQLite POSIX shared locks and releases guard locks on all open descriptors for files.
func guardUnlock(files map[guardFile]guardSpan) error {
	own, ok := OwnDescriptors()
	if !ok {
		return errors.New("Cannot enumerate open descriptors in this process, so guard locks remain active until close.")
	}
	var failed []error
	for file, span := range files {
		for _, fd := range guardMatching(own, file) {
			if err := guardRetake(fd, span); err != nil {
				failed = append(failed, fmt.Errorf("Failed to reacquire SQLite lock on descriptor %d: %w.", fd, err))
			}
			if err := guardGive(fd, span); err != nil {
				failed = append(failed, fmt.Errorf("Failed to release guard lock on descriptor %d: %w.", fd, err))
			}
		}
	}
	return errors.Join(failed...)
}

// guardRetake restores SQLite's POSIX shared record lock on fd/span in case a stray close dropped it while guarded.
func guardRetake(fd int, span guardSpan) error {
	lock := unix.Flock_t{Type: unix.F_RDLCK, Whence: io.SeekStart, Start: span.start, Len: span.length}
	return guardFcntl(fd, unix.F_SETLK, &lock)
}

// guardFcntl invokes FcntlFlock, retrying on EINTR.
func guardFcntl(fd, cmd int, lock *unix.Flock_t) error {
	for {
		err := unix.FcntlFlock(uintptr(fd), cmd, lock)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
