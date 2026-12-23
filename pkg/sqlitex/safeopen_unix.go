//go:build !windows

package sqlitex

import (
	"bytes"
	"cmp"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// parked is one descriptor OpenRegular keeps open after the reader that opened it is done.
type parked struct {
	file *os.File
	fd   int
	// The file the descriptor is on, when the stat at parking time told it.
	id    guardFile
	known bool
	// Resolved filesystem path opened by OpenRegular.
	name string
	// Whether the file read as neither a SQLite database nor a sidecar when parked, so it is kept only for the other descriptor on it.
	plain bool
	// The readers that hold the descriptor now, and when one last took or returned it, by the clock of safeFiles.
	users int
	used  uint64
}

// safeFiles retains descriptors opened by OpenRegular on SQLite databases, sidecars, or files concurrently held open by other descriptors
// in this process so closing a RegularFile never drops process-wide POSIX fcntl record locks. A descriptor stays parked only while closing
// it could drop locks: releaseParked closes it once no other process descriptor references the file and either the file is unlinked,
// was parked only due to a concurrent descriptor, or sits under a root where the owner ensures connections are not opening. The maps are
// made on first write.
var safeFiles struct {
	mu sync.Mutex
	// All parked descriptors, plus the primary parked descriptor per file ID shared by later readers.
	parked []*parked
	byID   map[guardFile]*parked
	// All active and parked file descriptors managed by OpenRegular.
	fds   map[int]bool
	clock uint64
}

// parkedFloor and parkedCeiling bound how many parked descriptors are kept before the least recently used are closed: an eighth of the
// descriptors this process may open, within these.
const (
	parkedFloor   = 32
	parkedCeiling = 512
)

// parkedMost returns how many parked descriptors are kept before the least recently used are closed.
func parkedMost() int {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		return parkedFloor
	}
	return int(min(max(uint64(limit.Cur)/8, parkedFloor), parkedCeiling))
}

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

// descriptorHasID reports whether any entry in descriptors refers to id.
func descriptorHasID(descriptors []Descriptor, id guardFile) bool {
	for _, d := range descriptors {
		if d.Dev == id.dev && d.Ino == id.ino {
			return true
		}
	}
	return false
}

// descriptorOpenElsewhere reports whether any descriptor in this process outside safeFiles refers to id (or whether enumeration failed).
func descriptorOpenElsewhere(id guardFile) bool {
	descriptors, listed := nonSafeDescriptors()
	if !listed {
		return true
	}
	return descriptorHasID(descriptors, id)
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
	releaseParked("")
	statID, hasStatID := fileIDOf(info)
	if hasStatID {
		if kept := reusableSafeFile(statID); kept != nil {
			// A parked descriptor keeps its original open permissions, so recheck read access for each new caller.
			if err := checkReadAccess(path); err != nil {
				returnSafeFile(kept)
				return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
			}
			if keptInfo, err := kept.file.Stat(); err == nil && keptInfo.Mode().IsRegular() {
				if current, err := os.Stat(path); err == nil && os.SameFile(keptInfo, current) {
					return &RegularFile{file: kept.file, info: current, name: path, done: kept.returned}, current, nil
				}
			}
			returnSafeFile(kept)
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
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, nil, err
	}
	fd := rawFD(f)
	safeFiles.mu.Lock()
	if fd >= 0 {
		if safeFiles.fds == nil {
			safeFiles.fds = map[int]bool{}
		}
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
	var head []byte
	if fd >= 0 && hasID {
		head, _ = preadOn(fd, openedID.dev, openedID.ino, len(sqliteMagic))
	}
	maybe := mayBeSQLiteFile(opened, path, head)
	mustKeep := !hasID
	if !maybe && !mustKeep {
		// List descriptors once after open and match both pre-open and post-open identities against the same slice.
		descriptors, listed := nonSafeDescriptors()
		if !listed || descriptorHasID(descriptors, openedID) || (hasStatID && statID != openedID && descriptorHasID(descriptors, statID)) {
			mustKeep = true
		}
	}
	if mustKeep || maybe {
		kept := parkSafeFile(f, fd, opened, path, !maybe, true)
		return &RegularFile{file: f, info: opened, name: path, done: kept.returned}, opened, nil
	}
	done := func() error {
		cur, statErr := f.Stat()
		curID, curOK := fileIDOf(cur)
		var latestHead []byte
		if fd >= 0 && curOK {
			latestHead, _ = preadOn(fd, curID.dev, curID.ino, len(sqliteMagic))
		}
		// Only list descriptors again when the file is not already known to be SQLite-like.
		maybe := statErr != nil || !curOK || mayBeSQLiteFile(cur, path, latestHead)
		if maybe || descriptorOpenElsewhere(curID) {
			parkSafeFile(f, fd, cur, path, !maybe, false)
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

// reusableSafeFile takes the descriptor parked for id for one more reader, if it still refers to id. The reader gives it back through
// returnSafeFile.
func reusableSafeFile(id guardFile) *parked {
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	kept := safeFiles.byID[id]
	if kept == nil || kept.fd < 0 || !refers(kept.fd, id.dev, id.ino) {
		return nil
	}
	safeFiles.clock++
	kept.users, kept.used = kept.users+1, safeFiles.clock
	return kept
}

// returnSafeFile gives back a parked descriptor a reader held.
func returnSafeFile(kept *parked) {
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	safeFiles.clock++
	kept.users, kept.used = max(kept.users-1, 0), safeFiles.clock
}

// returned implements RegularFile.Close by releasing the borrow via returnSafeFile.
func (kept *parked) returned() error {
	returnSafeFile(kept)
	return nil
}

// parkSafeFile retains f, opened by path, until releaseParked finds that closing it can drop no lock, and indexes it by device and
// inode for reuse. plain says the file read as no database, and held that the reader that opened it still holds it.
func parkSafeFile(f *os.File, fd int, info os.FileInfo, path string, plain, held bool) *parked {
	name := path
	if strings.IndexByte(path, 0) < 0 {
		name = cmp.Or(fsx.Resolved(path), path)
	}
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	safeFiles.clock++
	kept := &parked{file: f, fd: fd, name: name, plain: plain, used: safeFiles.clock}
	if held {
		kept.users = 1
	}
	kept.id, kept.known = fileIDOf(info)
	safeFiles.parked = append(safeFiles.parked, kept)
	if kept.known && safeFiles.byID[kept.id] == nil {
		if safeFiles.byID == nil {
			safeFiles.byID = map[guardFile]*parked{}
		}
		safeFiles.byID[kept.id] = kept
	}
	return kept
}

// ReleaseRegular closes OpenRegular descriptors parked on root, its -wal/-shm/-journal sidecars, and files
// beneath it when no other descriptor in this process references the same file, returning the count closed.
// The caller must serialize SQLite connection opens under root so none can open between descriptor inspection
// and close. Unreferenced parked descriptors are also closed regardless of path.
func ReleaseRegular(root string) int {
	if root == "" {
		return releaseParked("")
	}
	return releaseParked(cmp.Or(fsx.Resolved(root), root))
}

// underRoot reports whether name is root, one of its sidecar files, or a file beneath it.
func underRoot(name, root string) bool {
	if name == root || fsx.Within(name, root) {
		return true
	}
	return slices.ContainsFunc(sidecars, func(suffix string) bool { return name == root+suffix })
}

// releaseParked closes idle parked descriptors and returns the count closed. Because closing a descriptor drops
// all process-wide POSIX record locks on that file, a descriptor is only closed when no descriptor outside safeFiles
// references the file and either no connection can be opening it or it was not kept for SQLite:
//   - the file has been unlinked from all paths, so nothing can open it again
//   - the file is neither a SQLite database nor a sidecar and the other descriptor that caused parking is gone
//   - the file matches root, one of its sidecars, or a descendant under root where ReleaseRegular's caller
//     ensures connections are not opening
//
// Above parkedMost, the least recently used unshared descriptors are evicted (including databases) to avoid FD
// exhaustion. Any lock lost to a concurrent open in that narrow window is caught by the store's WAL guard.
func releaseParked(root string) int {
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	if len(safeFiles.parked) == 0 {
		return 0
	}
	type candidate struct {
		kept *parked
		id   guardFile
		// Whether the descriptor goes only to get back under parkedMost.
		spare bool
	}
	var candidates []candidate
	most := parkedMost()
	for _, kept := range safeFiles.parked {
		if kept.users > 0 || kept.fd < 0 {
			continue
		}
		info, err := kept.file.Stat()
		if err != nil {
			continue
		}
		id, ok := fileIDOf(info)
		st, _ := info.Sys().(*syscall.Stat_t)
		if !ok || st == nil {
			continue
		}
		// A file that read as no database when parked is read again, since it may have become one.
		plain := func() bool {
			head, _ := preadOn(kept.fd, id.dev, id.ino, len(sqliteMagic))
			return !mayBeSQLiteFile(info, kept.name, head)
		}
		switch {
		case st.Nlink == 0, root != "" && underRoot(kept.name, root), kept.plain && plain():
			candidates = append(candidates, candidate{kept: kept, id: id})
		case len(safeFiles.parked) > most:
			candidates = append(candidates, candidate{kept: kept, id: id, spare: true})
		}
	}
	if len(candidates) == 0 {
		return 0
	}
	own, listed := OwnDescriptors()
	if !listed {
		return 0
	}
	shared := map[guardFile]bool{}
	for _, d := range own {
		if !safeFiles.fds[d.FD] {
			shared[guardFile{dev: d.Dev, ino: d.Ino}] = true
		}
	}
	// Those closed for their own reason go first, then the spare ones from the least recently used.
	slices.SortStableFunc(candidates, func(a, b candidate) int {
		switch {
		case a.spare != b.spare && a.spare:
			return 1
		case a.spare != b.spare:
			return -1
		case a.spare:
			return cmp.Compare(a.kept.used, b.kept.used)
		}
		return 0
	})
	closed := 0
	for _, each := range candidates {
		if shared[each.id] || each.spare && len(safeFiles.parked) <= most {
			continue
		}
		forgetParked(each.kept)
		_ = each.kept.file.Close()
		closed++
	}
	return closed
}

// forgetParked removes kept from safeFiles before closing its descriptor and promotes the next parked
// descriptor for the same file ID if present. Caller must hold safeFiles.mu.
func forgetParked(kept *parked) {
	safeFiles.parked = slices.DeleteFunc(safeFiles.parked, func(each *parked) bool { return each == kept })
	delete(safeFiles.fds, kept.fd)
	if !kept.known || safeFiles.byID[kept.id] != kept {
		return
	}
	delete(safeFiles.byID, kept.id)
	for _, each := range safeFiles.parked {
		if each.known && each.id == kept.id {
			safeFiles.byID[kept.id] = each
			return
		}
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
