//go:build !windows

package detect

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
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Leading bytes of a SQLite database, of its write-ahead log in either byte order and of its rollback journal, and the suffixes of the
// sidecar files SQLite keeps next to a database.
var (
	sqliteHeader = []byte("SQLite format 3\x00")
	walMagicLE   = []byte{0x37, 0x7f, 0x06, 0x82}
	walMagicBE   = []byte{0x37, 0x7f, 0x06, 0x83}
	journalMagic = []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}
	sidecarExts  = []string{"-wal", "-shm", "-journal"}
)

// fileID names a file by its device and inode numbers.
type fileID struct{ dev, ino uint64 }

// scannedFiles holds the descriptors readScript reads through. POSIX record locks belong to the process and go with the first close of
// any descriptor on the file, so a descriptor on a SQLite database or sidecar file is never closed: a connection of this process may
// have opened and locked that file while the scan read it. Such a descriptor stays in all for the life of the process, which also keeps
// the garbage collector from closing it, and files lets later scans of the same file read through it instead of opening another. fds
// marks every descriptor readScript holds, open for a scan now or kept, so heldOpen never takes one of them for a connection's.
var scannedFiles = struct {
	mu    sync.Mutex
	files map[fileID]*os.File
	all   []*os.File
	fds   map[int]bool
}{files: map[fileID]*os.File{}, fds: map[int]bool{}}

// idOf returns the device and inode numbers info describes.
func idOf(info os.FileInfo) (fileID, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true
}

// heldOpen reports whether a SQLite connection of this process holds the regular file at path open as its database or as one of its
// sidecar files. Opening another descriptor on that file and closing it would drop the connection's POSIX locks, so such a file is never
// read. Descriptors readScript holds are not a connection's and do not count.
func heldOpen(path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	id, ok := idOf(info)
	if !ok {
		return false
	}
	descriptors, listed := connections()
	return listed && sqliteHeld(descriptors, id, path)
}

// connections lists the open descriptors of this process other than the ones readScript holds, or false when they cannot be listed.
func connections() ([]sqlitex.Descriptor, bool) {
	own, listed := sqlitex.OwnDescriptors()
	if !listed {
		return nil, false
	}
	scannedFiles.mu.Lock()
	defer scannedFiles.mu.Unlock()
	return slices.DeleteFunc(own, func(d sqlitex.Descriptor) bool { return scannedFiles.fds[d.FD] }), true
}

// sqliteHeld reports whether a descriptor in descriptors is open on the file id names and reads as a SQLite database, or reads as a
// sidecar file at path whose database a descriptor in descriptors reads as one.
func sqliteHeld(descriptors []sqlitex.Descriptor, id fileID, path string) bool {
	for _, d := range descriptors {
		if d.Dev != id.dev || d.Ino != id.ino {
			continue
		}
		head, ok := preadPrefix(d.FD, id, len(sqliteHeader))
		if ok && (bytes.HasPrefix(head, sqliteHeader) || sqliteSidecarHeld(descriptors, path, head)) {
			return true
		}
	}
	return false
}

// sqliteSidecarHeld reports whether path, as given or resolved, names a sidecar file that head shows is a write-ahead log or a rollback
// journal, or whose database a descriptor in descriptors reads as a SQLite database.
func sqliteSidecarHeld(descriptors []sqlitex.Descriptor, path string, head []byte) bool {
	for _, name := range pathForms(path) {
		for _, suffix := range sidecarExts {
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
			database, ok := idOf(info)
			if !ok {
				continue
			}
			for _, d := range descriptors {
				if d.Dev != database.dev || d.Ino != database.ino {
					continue
				}
				if got, ok := preadPrefix(d.FD, database, len(sqliteHeader)); ok && bytes.HasPrefix(got, sqliteHeader) {
					return true
				}
			}
		}
	}
	return false
}

// pathForms returns path and, when it differs, the path it resolves to through symbolic links.
func pathForms(path string) []string {
	forms := []string{path}
	if strings.IndexByte(path, 0) < 0 {
		if resolved := fsx.Resolved(path); resolved != "" && resolved != path {
			forms = append(forms, resolved)
		}
	}
	return forms
}

// openScript opens path for readScript: through the descriptor kept for it when an earlier scan found the file may be a database, else
// through a new one. done ends the read, given the bytes read from the start of the file. It closes a new descriptor unless the file
// may be a SQLite database or sidecar file, which keeps the descriptor for good, so no scan ever closes a descriptor on a file a SQLite
// connection of this process opened while the scan read it.
func openScript(path string) (*os.File, func(head []byte), error) {
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		if id, ok := idOf(info); ok {
			scannedFiles.mu.Lock()
			kept := scannedFiles.files[id]
			scannedFiles.mu.Unlock()
			if kept != nil {
				return kept, func([]byte) {}, nil
			}
		}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	// The descriptor number comes through the raw connection, since Fd would put a FIFO opened without blocking back into blocking mode.
	fd := -1
	if raw, err := f.SyscallConn(); err == nil {
		raw.Control(func(d uintptr) { fd = int(d) })
	}
	scannedFiles.mu.Lock()
	if fd >= 0 {
		scannedFiles.fds[fd] = true
	}
	scannedFiles.mu.Unlock()
	return f, func(head []byte) {
		// A descriptor that cannot be described leaves info nil, which databaseFile counts as a database.
		info, _ := f.Stat()
		if databaseFile(info, path, head) {
			keepScanned(f, info)
			return
		}
		scannedFiles.mu.Lock()
		if fd >= 0 {
			delete(scannedFiles.fds, fd)
		}
		f.Close()
		scannedFiles.mu.Unlock()
	}, nil
}

// databaseFile reports whether the file info describes, read from path with head as its first bytes, may be a SQLite database or
// sidecar file: a file that cannot be described, an empty regular file, which is how SQLite creates a database, a head too short to
// tell, a head with the signature of a database, log or journal, or the name of a sidecar file. Directories, devices and pipes are not.
func databaseFile(info os.FileInfo, path string, head []byte) bool {
	switch {
	case info == nil:
		return true
	case !info.Mode().IsRegular():
		return false
	case info.Size() == 0, int64(len(head)) < min(info.Size(), int64(len(sqliteHeader))):
		return true
	case bytes.HasPrefix(head, sqliteHeader), bytes.HasPrefix(head, walMagicLE), bytes.HasPrefix(head, walMagicBE),
		bytes.HasPrefix(head, journalMagic):
		return true
	}
	return slices.ContainsFunc(pathForms(path), func(name string) bool {
		return slices.ContainsFunc(sidecarExts, func(suffix string) bool { return strings.HasSuffix(name, suffix) })
	})
}

// keepScanned keeps f open for the life of the process and lets later scans of the file info describes read through it.
func keepScanned(f *os.File, info os.FileInfo) {
	scannedFiles.mu.Lock()
	defer scannedFiles.mu.Unlock()
	scannedFiles.all = append(scannedFiles.all, f)
	if info == nil {
		return
	}
	if id, ok := idOf(info); ok && scannedFiles.files[id] == nil {
		scannedFiles.files[id] = f
	}
}

// refersTo reports whether descriptor fd is open on the file id names.
func refersTo(fd int, id fileID) bool {
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstat(fd, &st)
	}
	return err == nil && uint64(st.Dev) == id.dev && uint64(st.Ino) == id.ino
}

// preadPrefix reads up to n bytes from the start of the file through descriptor fd without moving its offset, checking before and
// after the read that fd is still open on the file id names, since another goroutine may close the descriptor and reuse its number.
func preadPrefix(fd int, id fileID, n int) ([]byte, bool) {
	if !refersTo(fd, id) {
		return nil, false
	}
	buf := make([]byte, n)
	got, err := unix.Pread(fd, buf, 0)
	for errors.Is(err, unix.EINTR) {
		got, err = unix.Pread(fd, buf, 0)
	}
	if err != nil || got < 0 || !refersTo(fd, id) {
		return nil, false
	}
	return buf[:got], true
}
