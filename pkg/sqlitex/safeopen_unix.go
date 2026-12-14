//go:build !windows

package sqlitex

import (
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// safeFiles retains descriptors opened by OpenRegular on SQLite databases, sidecars, or files concurrently held open by other descriptors
// in this process, so closing a RegularFile never drops process-wide POSIX fcntl record locks.
var safeFiles = struct {
	mu    sync.Mutex
	files map[guardFile]*os.File
	all   []*os.File
	fds   map[int]bool
}{files: map[guardFile]*os.File{}, fds: map[int]bool{}}

// isSafeOpenFD reports whether fd is currently managed or parked by OpenRegular.
func isSafeOpenFD(fd int) bool {
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	return safeFiles.fds[fd]
}

// fileIDOf extracts the device and inode pair from info.
func fileIDOf(info os.FileInfo) (guardFile, bool) {
	if info == nil {
		return guardFile{}, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return guardFile{}, false
	}
	return guardFile{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}

// KeptRegular returns the parked descriptor retained for info's device and inode, or nil when none is parked.
func KeptRegular(info os.FileInfo) *os.File {
	id, ok := fileIDOf(info)
	if !ok {
		return nil
	}
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	return safeFiles.files[id]
}

// HeldOpen reports whether an active SQLite connection in this process holds the regular file at path open as its database or as one of
// its sidecar files (-wal, -shm, -journal). Descriptors managed by OpenRegular itself do not count as active SQLite connections.
func HeldOpen(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	id, ok := fileIDOf(info)
	if !ok {
		return false
	}
	descriptors, listed := nonSafeDescriptors()
	return listed && sqliteDescriptorHeld(descriptors, id, path)
}

// nonSafeDescriptors lists open descriptors of this process excluding those managed or parked by OpenRegular.
func nonSafeDescriptors() ([]Descriptor, bool) {
	own, listed := OwnDescriptors()
	if !listed {
		return nil, false
	}
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	return slices.DeleteFunc(own, func(d Descriptor) bool { return safeFiles.fds[d.FD] }), true
}

// descriptorOpenElsewhere reports whether any descriptor in this process outside safeFiles refers to id (or whether enumeration failed).
func descriptorOpenElsewhere(id guardFile) bool {
	descriptors, listed := nonSafeDescriptors()
	if !listed {
		return true
	}
	for _, d := range descriptors {
		if d.Dev == id.dev && d.Ino == id.ino {
			return true
		}
	}
	return false
}

// sqliteDescriptorHeld reports whether descriptors contains an open descriptor on id reading as a SQLite database or active sidecar.
func sqliteDescriptorHeld(descriptors []Descriptor, id guardFile, path string) bool {
	for _, d := range descriptors {
		if d.Dev != id.dev || d.Ino != id.ino {
			continue
		}
		head, ok := preadOn(d.FD, id.dev, id.ino, len(sqliteMagic))
		if ok && (bytes.HasPrefix(head, sqliteMagic) || sqliteSidecarDescriptorHeld(descriptors, path, head)) {
			return true
		}
	}
	return false
}

// sqliteSidecarDescriptorHeld reports whether path (as given or resolved) names a sidecar file whose header matches WAL/journal magic or
// whose base database file is open as a SQLite database in descriptors.
func sqliteSidecarDescriptorHeld(descriptors []Descriptor, path string, head []byte) bool {
	for _, name := range safePathForms(path) {
		for _, suffix := range sidecars {
			base, ok := strings.CutSuffix(name, suffix)
			if !ok || base == "" {
				continue
			}
			if suffix == "-wal" && (bytes.HasPrefix(head, walMagicLE) || bytes.HasPrefix(head, walMagicBE)) ||
				suffix == "-journal" && bytes.HasPrefix(head, journalMagic) {
				return true
			}
			info, err := os.Stat(base)
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			dbID, ok := fileIDOf(info)
			if !ok {
				continue
			}
			for _, d := range descriptors {
				if d.Dev != dbID.dev || d.Ino != dbID.ino {
					continue
				}
				if got, ok := preadOn(d.FD, dbID.dev, dbID.ino, len(sqliteMagic)); ok && bytes.HasPrefix(got, sqliteMagic) {
					return true
				}
			}
		}
	}
	return false
}

// safePathForms returns path and, when distinct and NUL-free, its symlink-resolved path.
func safePathForms(path string) []string {
	forms := []string{path}
	if strings.IndexByte(path, 0) < 0 {
		if resolved := fsx.Resolved(path); resolved != "" && resolved != path {
			forms = append(forms, resolved)
		}
	}
	return forms
}

// OpenRegular opens a regular file for reading without blocking on FIFOs or device nodes and without dropping process-wide POSIX fcntl
// record locks held by SQLite connections in this process. When path exists as a directory or special file, it returns (nil, info,
// ErrNotRegular) without opening a descriptor on FIFOs or devices.
func OpenRegular(path string) (*RegularFile, os.FileInfo, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	info := linfo
	if linfo.Mode()&os.ModeSymlink != 0 {
		info, err = os.Stat(path)
		if err != nil {
			return nil, nil, err
		}
	}
	if !info.Mode().IsRegular() {
		return nil, info, ErrNotRegular
	}
	if id, ok := fileIDOf(info); ok {
		if kept := reusableSafeFile(id); kept != nil {
			if keptInfo, err := kept.Stat(); err == nil && keptInfo.Mode().IsRegular() {
				return &RegularFile{file: kept, info: keptInfo, name: path}, keptInfo, nil
			}
		}
	}
	if info.Size() == 0 {
		if err := checkReadAccess(path); err != nil {
			return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
		}
		if cur, err := os.Stat(path); err == nil && cur.Mode().IsRegular() && cur.Size() == 0 {
			return &RegularFile{info: cur, name: path}, cur, nil
		}
	}
	mustKeep := false
	if id, ok := fileIDOf(info); ok && descriptorOpenElsewhere(id) {
		mustKeep = true
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := rawFD(f)
	safeFiles.mu.Lock()
	if fd >= 0 {
		safeFiles.fds[fd] = true
	}
	safeFiles.mu.Unlock()
	opened, err := f.Stat()
	if err != nil {
		releaseTempFD(f, fd)
		return nil, nil, err
	}
	if !opened.Mode().IsRegular() {
		// If a race swapped path to a non-regular entry, closing a FIFO/device FD holds no fcntl locks on regular databases.
		releaseTempFD(f, fd)
		return nil, opened, ErrNotRegular
	}
	openedID, hasID := fileIDOf(opened)
	if !hasID || descriptorOpenElsewhere(openedID) {
		mustKeep = true
	}
	var head []byte
	if fd >= 0 && hasID {
		head, _ = preadOn(fd, openedID.dev, openedID.ino, len(sqliteMagic))
	}
	if mustKeep || mayBeSQLiteFile(opened, path, head) {
		parkSafeFile(f, opened)
		return &RegularFile{file: f, info: opened, name: path}, opened, nil
	}
	done := func() error {
		cur, statErr := f.Stat()
		curID, curOK := fileIDOf(cur)
		var latestHead []byte
		if fd >= 0 && curOK {
			latestHead, _ = preadOn(fd, curID.dev, curID.ino, len(sqliteMagic))
		}
		if statErr != nil || !curOK || descriptorOpenElsewhere(curID) || mayBeSQLiteFile(cur, path, latestHead) {
			parkSafeFile(f, cur)
			return nil
		}
		safeFiles.mu.Lock()
		if fd >= 0 {
			delete(safeFiles.fds, fd)
		}
		err := f.Close()
		safeFiles.mu.Unlock()
		return err
	}
	return &RegularFile{file: f, info: opened, name: path, done: done}, opened, nil
}

// reusableSafeFile returns an already-parked descriptor for id if it still refers to id.
func reusableSafeFile(id guardFile) *os.File {
	safeFiles.mu.Lock()
	kept := safeFiles.files[id]
	safeFiles.mu.Unlock()
	if kept == nil {
		return nil
	}
	if fd := rawFD(kept); fd >= 0 && refers(fd, id.dev, id.ino) {
		return kept
	}
	return nil
}

// parkSafeFile retains f for the life of the process and indexes it by device and inode for reuse.
func parkSafeFile(f *os.File, info os.FileInfo) {
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	if !slices.Contains(safeFiles.all, f) {
		safeFiles.all = append(safeFiles.all, f)
	}
	if id, ok := fileIDOf(info); ok && safeFiles.files[id] == nil {
		safeFiles.files[id] = f
	}
}

// releaseTempFD removes fd from safeFiles.fds and closes f.
func releaseTempFD(f *os.File, fd int) {
	safeFiles.mu.Lock()
	if fd >= 0 {
		delete(safeFiles.fds, fd)
	}
	_ = f.Close()
	safeFiles.mu.Unlock()
}

// rawFD extracts the file descriptor number without putting a non-blocking descriptor into blocking mode.
func rawFD(f *os.File) int {
	fd := -1
	if raw, err := f.SyscallConn(); err == nil {
		_ = raw.Control(func(d uintptr) { fd = int(d) })
	}
	return fd
}

// checkReadAccess checks read permission for path using effective credentials without opening or closing a file descriptor.
func checkReadAccess(path string) error {
	err := unix.Faccessat(unix.AT_FDCWD, path, unix.R_OK, unix.AT_EACCESS)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		return unix.Access(path, unix.R_OK)
	}
	return err
}

// mayBeSQLiteFile reports whether info/path/head may represent a SQLite database or sidecar file whose descriptor must never be closed.
func mayBeSQLiteFile(info os.FileInfo, path string, head []byte) bool {
	switch {
	case info == nil:
		return true
	case !info.Mode().IsRegular():
		return false
	case info.Size() == 0, int64(len(head)) < min(info.Size(), int64(len(sqliteMagic))):
		return true
	case bytes.HasPrefix(head, sqliteMagic), bytes.HasPrefix(head, walMagicLE), bytes.HasPrefix(head, walMagicBE),
		bytes.HasPrefix(head, journalMagic):
		return true
	}
	return slices.ContainsFunc(safePathForms(path), func(name string) bool {
		return slices.ContainsFunc(sidecars, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
	})
}
