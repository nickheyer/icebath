package fsx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// dirtyMost is the most data waiting to be written anywhere on the computer with which one flush of a whole filesystem stays cheaper
// than flushing a batch path by path. Past it, that flush would wait on other programs' writes.
const dirtyMost = 64 << 20

// flush makes files and folders durable. When all of them are on one filesystem, the kernel reports write errors to a whole-filesystem
// flush, and little else waits to be written, one syncfs flushes the whole filesystem at once. Otherwise each path is flushed on its
// own, files before folders.
func flush(ctx context.Context, files, folders []string) error {
	if len(files)+len(folders) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if at, ok := oneFilesystem(files, folders); ok && syncfsReports() && dirtyLittle() {
		if flushed, err := syncWhole(at); flushed {
			return err
		}
	}
	return flushEach(ctx, files, folders)
}

// oneFilesystem reports whether every path is on one device, with a folder on it to flush the filesystem through. A path that cannot be
// read reports false, so flushing path by path reports its error.
func oneFilesystem(files, folders []string) (string, bool) {
	at := ""
	if len(folders) > 0 {
		at = folders[0]
	} else {
		at = filepath.Dir(files[0])
	}
	var st unix.Stat_t
	if unix.Lstat(at, &st) != nil {
		return "", false
	}
	device := st.Dev
	for _, group := range [][]string{files, folders} {
		for _, p := range group {
			if unix.Lstat(p, &st) != nil || st.Dev != device {
				return "", false
			}
		}
	}
	return at, true
}

// syncWhole flushes the whole filesystem holding folder at with syncfs. It reports false when the folder cannot be opened or the call is
// missing or refused there, so the caller flushes path by path instead. An unseen write error on the filesystem is reported to the first
// syncfs through any descriptor opened after it, so opening the folder here loses no error the batch's writes met.
func syncWhole(at string) (bool, error) {
	fd, err := unix.Open(at, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, nil
	}
	defer unix.Close(fd)
	for {
		err = unix.Syncfs(fd)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) {
		return false, nil
	}
	return true, err
}

// syncfsReports reports whether syncfs returns the write errors of the filesystem it flushes, which Linux does from 5.8 on. Before that
// a failed write could go unreported, so batches are flushed path by path there.
var syncfsReports = sync.OnceValue(func() bool {
	var name unix.Utsname
	if unix.Uname(&name) != nil {
		return false
	}
	major, rest, _ := strings.Cut(unix.ByteSliceToString(name.Release[:]), ".")
	high, errHigh := strconv.Atoi(major)
	low, errLow := strconv.Atoi(leadingDigits(rest))
	return errHigh == nil && errLow == nil && (high > 5 || high == 5 && low >= 8)
})

// leadingDigits returns the digits text starts with.
func leadingDigits(text string) string {
	end := 0
	for end < len(text) && text[end] >= '0' && text[end] <= '9' {
		end++
	}
	return text[:end]
}

// dirtyLittle reports whether no more than dirtyMost waits to be written on the whole computer, from the Dirty and Writeback lines of
// /proc/meminfo. When that file cannot be read, the amount is taken to be small.
func dirtyLittle() bool {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return true
	}
	var waiting int64
	for _, line := range strings.Split(string(data), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if !ok || key != "Dirty" && key != "Writeback" {
			continue
		}
		if fields := strings.Fields(rest); len(fields) > 0 {
			if kb, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
				waiting += kb << 10
			}
		}
	}
	return waiting <= dirtyMost
}
