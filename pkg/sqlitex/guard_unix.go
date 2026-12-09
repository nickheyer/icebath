//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package sqlitex

import (
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/unix"
)

const (
	// pendingByte is where the lock page starts: a page in the database file that SQLite reserves for locks and never writes
	pendingByte = 0x40000000
	// sharedFirst and sharedSize span the range every connection reading the database locks shared. A connection that ends the write-ahead
	// log when it closes must first lock this whole range alone
	sharedFirst = pendingByte + 2
	sharedSize  = 510
	// guardBatch is how many descriptor numbers one poll call asks about
	guardBatch = 1024
	// guardCeiling caps how many descriptor numbers a probe asks about, counting from zero. Systems hand out numbers below the open file
	// limit, and none sets that limit past this cap unless an administrator raises it
	guardCeiling = 1 << 20
)

// guardTarget is one file the guard locks for a database, written as the suffix SQLite adds to the database path, and its byte range
type guardTarget struct {
	suffix string
	span   guardSpan
}

// guardDatabase is the shared range in the database file, the target every unix system locks
var guardDatabase = guardTarget{span: guardSpan{start: sharedFirst, length: sharedSize}}

// OwnDescriptors lists every file descriptor this process has open, each with the device number and inode number of its file. The list
// comes from the system and never opens or closes the files themselves. It reports false when the system has no way to find the
// descriptors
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

// guardProbed finds the open descriptor numbers by asking poll about every number below the open file limit, guardBatch numbers at a
// time. Poll marks a number with no open descriptor as invalid and touches nothing else. False when the limit or poll fails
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

// guardStat identifies the file at path, following links the way SQLite does when it opens the path. False when it is not there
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

// guardFstat identifies the file a descriptor refers to. False when the descriptor is closed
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

// on reports whether the listing entry refers to the file
func (d Descriptor) on(file guardFile) bool { return d.Dev == file.dev && d.Ino == file.ino }

// guardStill reports whether the descriptor refers to the file at this moment
func guardStill(fd int, file guardFile) bool {
	now, ok := guardFstat(fd)
	return ok && now == file
}

// guardMatching returns the descriptor numbers in the listing that refer to the file, checked again at this moment. A number closed and
// opened again since the listing may refer to another file now. The guard leaves that number out, so it never locks or unlocks a file
// it did not mean
func guardMatching(own []Descriptor, file guardFile) []int {
	var out []int
	for _, d := range own {
		if d.on(file) && guardStill(d.FD, file) {
			out = append(out, d.FD)
		}
	}
	return out
}

// guardWAL reports whether a database header marks a file that runs a write-ahead log. SQLite writes 2 as the read and the write version
// in the header of such a file
func guardWAL(header []byte) bool {
	return len(header) >= 20 && string(header[:16]) == "SQLite format 3\x00" && header[18] == 2 && header[19] == 2
}

// guardLogged reports whether the database runs a write-ahead log, read from its header through a descriptor already open on it, so the
// check opens and closes nothing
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

// guardLock takes the guard lock on every descriptor this process has open on the files guardTargets names for the database at path, and
// returns the files it locked with the range in each. A database that keeps a rollback journal, or that is not there, is left unlocked
func guardLock(path string) (map[guardFile]guardSpan, error) {
	locked := map[guardFile]guardSpan{}
	database, ok := guardStat(path)
	if !ok {
		return locked, nil
	}
	own, ok := OwnDescriptors()
	if !ok {
		return locked, fmt.Errorf("The files this process has open can't be listed, so the write-ahead log for %s has no guard against "+
			"a close elsewhere in this process.", path)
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
				failed = append(failed, fmt.Errorf("Descriptor %d on %s could not be locked: %w.", fd, path+target.suffix, err))
				continue
			}
			if took {
				locked[file] = target.span
			}
		}
	}
	return locked, errors.Join(failed...)
}

// guardUnlock gives up the guard lock on every descriptor still open on the files, once no handle guards them. SQLite's own record lock
// goes back on each range first, so its connection is never left without a lock while it is still open
func guardUnlock(files map[guardFile]guardSpan) error {
	own, ok := OwnDescriptors()
	if !ok {
		return errors.New("The files this process has open can't be listed, so the guard keeps its locks until the database closes.")
	}
	var failed []error
	for file, span := range files {
		for _, fd := range guardMatching(own, file) {
			if err := guardRetake(fd, span); err != nil {
				failed = append(failed, fmt.Errorf("SQLite's lock on descriptor %d could not be taken again: %w.", fd, err))
			}
			if err := guardGive(fd, span); err != nil {
				failed = append(failed, fmt.Errorf("The guard lock on descriptor %d could not be given up: %w.", fd, err))
			}
		}
	}
	return errors.Join(failed...)
}

// guardRetake takes the shared record lock SQLite keeps on the range for this process, which a close elsewhere may have dropped. While
// the guard is in place no other process can have the range for writing, so the lock is always granted
func guardRetake(fd int, span guardSpan) error {
	lock := unix.Flock_t{Type: unix.F_RDLCK, Whence: io.SeekStart, Start: span.start, Len: span.length}
	return guardFcntl(fd, unix.F_SETLK, &lock)
}

// guardFcntl runs one lock command on the descriptor, again when a signal interrupts it
func guardFcntl(fd, cmd int, lock *unix.Flock_t) error {
	for {
		err := unix.FcntlFlock(uintptr(fd), cmd, lock)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
