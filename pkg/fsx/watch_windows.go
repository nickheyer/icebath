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

// changeNotes selects the changes that a watched folder reports: names made, removed or renamed, and entries written, grown or changed.
const changeNotes = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME | windows.FILE_NOTIFY_CHANGE_ATTRIBUTES |
	windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE

// These action codes mark a change record that adds, removes or renames a name in a folder.
const (
	actionAdded      = 1
	actionRemoved    = 2
	actionRenamedOld = 4
	actionRenamedNew = 5
)

// lostMost is how many reads in a row may lose their changes before the folder counts as one that can't be watched.
const lostMost = 8

// sysWatch watches folders through ReadDirectoryChangesW, with one reader per folder.
type sysWatch struct {
	w       *Watch
	mu      sync.Mutex
	folders map[string]*folderWatch
	want    map[string]*watchTarget
	closed  bool
}

// folderWatch is one folder's reader: its handle, the event that stops it, and the event that a finished read sets.
// Windows writes each read's result into overlapped and words after the call has returned.
// Both therefore live here on the heap and not on the reader's stack, because the Go runtime moves stacks.
type folderWatch struct {
	handle     windows.Handle
	stop       windows.Handle
	ready      windows.Handle
	overlapped windows.Overlapped
	words      []uint32
	// volume and index identify the folder that the handle was opened on
	volume uint32
	index  uint64
}

func newSysWatch(w *Watch) (*sysWatch, error) {
	return &sysWatch{w: w, folders: map[string]*folderWatch{}}, nil
}

// arm starts a reader for each folder in want and stops the readers that are not needed any more.
// It also stops and restarts a reader when its path leads to a different folder now.
// It reports whether every folder in want has a reader.
// A folder that is watched only for its own removal and renaming gets no reader, because a folder's handle does not report either, and
// because Windows refuses to rename a folder while a file below it is open.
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

// folderID returns the volume serial number and the file index for the folder that the handle is open on.
func folderID(handle windows.Handle) (volume uint32, index uint64, err error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return 0, 0, err
	}
	return info.VolumeSerialNumber, uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow), nil
}

// leads reports whether the path still leads to the folder that the reader's handle was opened on.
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

// start opens the folder and starts a reader that runs until the folder's stop event is set.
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
	// The change records are read as 32-bit words, so the buffer is a word slice that keeps them aligned
	f := &folderWatch{handle: handle, stop: stop, ready: ready, words: make([]uint32, 16<<10), volume: volume, index: index}
	go s.read(dir, f)
	return f, nil
}

// read reports each batch that changes a watched name in the folder, until the folder's stop event is set.
// It stays on one thread, because Windows cancels a pending read when the thread that started it exits.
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
			// The read did not start, so there is nothing to cancel
			s.gone(dir, f)
			return
		}
		which, err := windows.WaitForMultipleObjects([]windows.Handle{f.ready, f.stop}, false, windows.INFINITE)
		if err != nil || which != windows.WAIT_OBJECT_0 {
			// The pending read is cancelled and waited for, because Windows writes into the buffer until the read has ended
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
			// The buffer overflowed many times in a row, so the folder counts as one that can't be watched
			s.gone(dir, f)
			return
		}
		// The watch looks for its folders again before the caller is told, so the caller's next look comes after they are watched
		if rearm {
			s.w.rearm()
		}
		if relevant {
			s.w.tell()
		}
	}
}

// changes reads a batch's records and reports whether one changes a watched name, and whether a watched name was added, removed or
// renamed.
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

// gone removes a folder after its reader stopped on its own, for example because the folder was removed.
// It marks the watch as incomplete, so the caller uses its own timer until Works has started the reader again.
func (s *sysWatch) gone(dir string, f *folderWatch) {
	s.mu.Lock()
	if s.folders[dir] == f {
		delete(s.folders, dir)
	}
	s.mu.Unlock()
	s.w.fell()
}

// untoldFolder reports whether a change in the folder may come without a notice.
// That is the case unless the folder sits on a fixed, removable or RAM disk in this computer.
// A network share is not such a disk, whether the path reaches it by its UNC name, through a drive letter or through a link.
func untoldFolder(dir string) bool {
	full, err := filepath.EvalSymlinks(dir)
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

// untoldFile returns false, because Windows never mounts a file over a name and a file always sits on its folder's disk.
func untoldFile(string) bool {
	return false
}

// wantsFold reports whether the target looks for a change to the named entry, and compares names without case as Windows does.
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
