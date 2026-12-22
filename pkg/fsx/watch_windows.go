//go:build windows

package fsx

import (
	"encoding/binary"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// changeNotes selects ReadDirectoryChangesW notification flags for entry renames, creations, deletions, attributes, size, and writes.
const changeNotes = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME | windows.FILE_NOTIFY_CHANGE_ATTRIBUTES |
	windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE

// Directory change action codes indicating entry creation, deletion, or rename.
const (
	actionAdded      = 1
	actionRemoved    = 2
	actionRenamedOld = 4
	actionRenamedNew = 5
)

// lostMost is the maximum consecutive buffer overflows tolerated before marking a directory unwatched.
const lostMost = 8

// sysWatch monitors directories on Windows using one ReadDirectoryChangesW reader goroutine per directory.
type sysWatch struct {
	w       *Watch
	mu      sync.Mutex
	folders map[string]*folderWatch
	want    map[string]*watchTarget
	closed  bool
	// readers counts the reader goroutines, each started while closed is unset.
	readers sync.WaitGroup
}

// folderWatch stores per-directory Windows watch handles and heap-allocated I/O buffers.
// Overlapped and words live on the heap because ReadDirectoryChangesW writes to them asynchronously across stack moves.
type folderWatch struct {
	handle     windows.Handle
	stop       windows.Handle
	ready      windows.Handle
	overlapped windows.Overlapped
	words      []uint32
	// volume and index identify the directory handle opened for this watcher.
	volume uint32
	index  uint64
}

func newSysWatch(w *Watch) (*sysWatch, error) {
	return &sysWatch{w: w, folders: map[string]*folderWatch{}}, nil
}

// arm starts readers for directories in want, stops obsolete or replaced readers, and returns true if all succeeded.
// Ancestor directories in self-only mode are skipped because Windows prevents renaming open subdirectories anyway.
func (s *sysWatch) arm(want map[string]*watchTarget, _ bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.want = want
	for dir, f := range s.folders {
		if target, ok := want[dir]; !ok || target.self() || !f.leads(dir) {
			windows.SetEvent(f.stop)
			delete(s.folders, dir)
		}
	}
	whole := true
	for dir, target := range want {
		if _, ok := s.folders[dir]; ok || target.self() {
			continue
		}
		f, err := s.start(dir)
		if err != nil {
			whole = false
			continue
		}
		s.folders[dir] = f
	}
	return whole
}

func (s *sysWatch) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for dir, f := range s.folders {
		windows.SetEvent(f.stop)
		delete(s.folders, dir)
	}
}

// wait blocks until every reader has cancelled its pending read, closed its handles and returned.
func (s *sysWatch) wait() {
	s.readers.Wait()
}

// folderID returns the Windows volume serial number and file index for handle.
func folderID(handle windows.Handle) (volume uint32, index uint64, err error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, 0, err
	}
	return info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), nil
}

// leads reports whether dir still resolves to the same volume and file index as f.
func (f *folderWatch) leads(dir string) bool {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return false
	}
	handle, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	volume, index, err := folderID(handle)
	return err == nil && volume == f.volume && index == f.index
}

// start opens dir and launches its asynchronous ReadDirectoryChangesW reader goroutine.
func (s *sysWatch) start(dir string) (*folderWatch, error) {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return nil, err
	}
	volume, index, err := folderID(handle)
	if err != nil {
		windows.CloseHandle(handle)
		return nil, err
	}
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(handle)
		return nil, err
	}
	ready, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		windows.CloseHandle(handle)
		windows.CloseHandle(stop)
		return nil, err
	}
	// Allocate a uint32 slice so the notification buffer maintains 4-byte alignment.
	f := &folderWatch{handle: handle, stop: stop, ready: ready, words: make([]uint32, 16<<10), volume: volume, index: index}
	s.readers.Go(func() { s.read(dir, f) })
	return f, nil
}

// read pumps ReadDirectoryChangesW notifications for dir until stopped or broken.
// The goroutine is locked to an OS thread because Windows cancels pending I/O when the initiating thread exits.
func (s *sysWatch) read(dir string, f *folderWatch) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer windows.CloseHandle(f.handle)
	defer windows.CloseHandle(f.stop)
	defer windows.CloseHandle(f.ready)
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&f.words[0])), len(f.words)*4)
	lost := 0
	for {
		f.overlapped = windows.Overlapped{HEvent: f.ready}
		windows.ResetEvent(f.ready)
		if err := windows.ReadDirectoryChanges(f.handle, &buf[0], uint32(len(buf)), false, changeNotes, nil, &f.overlapped, 0); err != nil {
			// Read never started, so no cancellation is needed.
			s.gone(dir, f)
			return
		}
		which, err := windows.WaitForMultipleObjects([]windows.Handle{f.ready, f.stop}, false, windows.INFINITE)
		if err != nil || which != windows.WAIT_OBJECT_0 {
			// Cancel and wait for the pending overlapped I/O so Windows stops writing to f's buffer before return.
			windows.CancelIoEx(f.handle, &f.overlapped)
			var done uint32
			windows.GetOverlappedResult(f.handle, &f.overlapped, &done, true)
			if err != nil {
				s.gone(dir, f)
			}
			return
		}
		var size uint32
		err = windows.GetOverlappedResult(f.handle, &f.overlapped, &size, false)
		if err != nil && err != windows.ERROR_NOTIFY_ENUM_DIR {
			s.gone(dir, f)
			return
		}
		relevant, rearm := true, true
		if err == nil && size > 0 {
			lost = 0
			relevant, rearm = s.changes(dir, buf[:size])
		} else if lost++; lost > lostMost {
			// Repeated buffer overflows indicate the directory cannot be watched reliably.
			s.gone(dir, f)
			return
		}
		// Rearm before signaling callers so subsequent checks see updated watches.
		if rearm {
			s.w.rearm()
		}
		if relevant {
			s.w.tell()
		}
	}
}

// changes parses a ReadDirectoryChangesW buffer and reports whether any watched entry changed or requires rearming.
func (s *sysWatch) changes(dir string, buf []byte) (relevant, rearm bool) {
	s.mu.Lock()
	target := s.want[dir]
	s.mu.Unlock()
	for at := 0; at+12 <= len(buf); {
		next := int(binary.LittleEndian.Uint32(buf[at:]))
		action := binary.LittleEndian.Uint32(buf[at+4:])
		length := int(binary.LittleEndian.Uint32(buf[at+8:]))
		if at+12+length > len(buf) {
			break
		}
		units := make([]uint16, length/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(buf[at+12+2*i:])
		}
		if name := string(utf16.Decode(units)); target.wantsFold(name) {
			relevant = true
			switch action {
			case actionAdded, actionRemoved, actionRenamedOld, actionRenamedNew:
				rearm = true
			}
		}
		if next == 0 {
			break
		}
		at += next
	}
	return relevant, rearm
}

// gone removes a stopped folderWatch (e.g. after directory deletion) and marks the Watch incomplete.
func (s *sysWatch) gone(dir string, f *folderWatch) {
	s.mu.Lock()
	if s.folders[dir] == f {
		delete(s.folders, dir)
	}
	s.mu.Unlock()
	s.w.fell()
}

// untoldFolder reports whether dir lies outside a local fixed, removable, or RAM disk (such as a network share or UNC path).
func untoldFolder(dir string) bool {
	full, err := Real(dir)
	if err != nil || strings.HasPrefix(full, `\\`) {
		return true
	}
	volume := filepath.VolumeName(full)
	if volume == "" {
		return true
	}
	root, err := windows.UTF16PtrFromString(volume + `\`)
	if err != nil {
		return true
	}
	switch windows.GetDriveType(root) {
	case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_RAMDISK:
		return false
	}
	return true
}

// untoldFile returns false because files always share their parent directory's disk on Windows.
func untoldFile(string) bool {
	return false
}

// wantsFold reports whether t monitors name using case-insensitive Windows filename matching.
func (t *watchTarget) wantsFold(name string) bool {
	if t == nil {
		return false
	}
	if t.all || name == "" {
		return true
	}
	for want := range t.names {
		if strings.EqualFold(want, name) {
			return true
		}
	}
	return false
}
