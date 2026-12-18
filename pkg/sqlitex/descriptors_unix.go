//go:build !windows

package sqlitex

import (
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

const (
	// guardBatch is the number of descriptors checked per poll call when probing.
	guardBatch = 1024
	// guardCeiling caps descriptor probing when RLIMIT_NOFILE is higher.
	guardCeiling = 1 << 20
)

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

// guardListed parses numeric descriptor entries from dir.
func guardListed(dir string) ([]int, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	out := make([]int, 0, len(entries))
	for _, entry := range entries {
		if fd, err := strconv.Atoi(entry.Name()); err == nil {
			out = append(out, fd)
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
