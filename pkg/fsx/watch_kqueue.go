//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

import (
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// vnodeNotes selects the events that a watched folder or file reports: a write, a growth, changed attributes, removal and renaming.
// A folder reports a write when an entry is made, removed or renamed in it, and reports nothing when a file in it is written.
const vnodeNotes = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_ATTRIB | unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE

// selfNotes selects the events for a folder that is watched only because a watched folder lies below it: its own removal and renaming.
const selfNotes = unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE

// sysWatch watches folders through kqueue, with one open descriptor per folder.
// A watch that may open files also keeps one descriptor per named file, because only the file itself reports a write in place.
type sysWatch struct {
	w    *Watch
	kq   int
	wake [2]int
	mu   sync.Mutex
	// fds maps each watched path to its descriptor, paths maps each descriptor to its path, and files maps each descriptor to the
	// device and inode that it was opened on
	fds   map[string]int
	paths map[int]string
	files map[int][2]uint64
	// notes maps each descriptor to the events that it reports
	notes map[int]uint32
	// folders lists the watched folders and the entries that each one looks for
	folders map[string]*watchTarget
	closed  bool
}

func newSysWatch(w *Watch) (*sysWatch, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(kq)
	s := &sysWatch{w: w, kq: kq, fds: map[string]int{}, paths: map[int]string{}, files: map[int][2]uint64{}, notes: map[int]uint32{},
		folders: map[string]*watchTarget{}}
	if err := unix.Pipe(s.wake[:]); err != nil {
		unix.Close(kq)
		return nil, err
	}
	unix.CloseOnExec(s.wake[0])
	unix.CloseOnExec(s.wake[1])
	var ev unix.Kevent_t
	unix.SetKevent(&ev, s.wake[0], unix.EVFILT_READ, unix.EV_ADD|unix.EV_ENABLE)
	if _, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
		unix.Close(kq)
		unix.Close(s.wake[0])
		unix.Close(s.wake[1])
		return nil, err
	}
	go s.read()
	return s, nil
}

// arm watches the folders in want and closes the descriptors that are not needed any more.
// Unless names is set, it also watches every file that a folder looks for by name.
// It reports whether every folder is watched, and every such file that exists.
func (s *sysWatch) arm(want map[string]*watchTarget, names bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.folders = want
	// Each path maps to the events that its descriptor must report
	notes := map[string]uint32{}
	// A path in files is a named file, which may be missing, and every other path is a folder, which must exist
	files := map[string]bool{}
	for dir, target := range want {
		if target.self() {
			notes[dir] = selfNotes
		} else {
			notes[dir] = vnodeNotes
		}
	}
	if !names {
		for dir, target := range want {
			for name := range target.names {
				if path := filepath.Join(dir, name); notes[path] == 0 {
					notes[path], files[path] = vnodeNotes, true
				}
			}
		}
	}
	for path, fd := range s.fds {
		if notes[path] == 0 || !s.same(fd, path) {
			s.drop(path, fd)
		}
	}
	whole := true
	for path, need := range notes {
		fd, open := s.fds[path]
		if open && s.notes[fd] == need {
			continue
		}
		if !open {
			var err error
			if fd, err = unix.Open(path, watchOpen, 0); err != nil {
				// A missing file is not a failure, because its folder reports when it appears.
				// A folder further up that this user may not open is skipped, because only an administrator can rename it
				missing := files[path] && (err == unix.ENOENT || err == unix.ENOTDIR)
				if !missing && !(need == selfNotes && err == unix.EACCES) {
					whole = false
				}
				continue
			}
			var st unix.Stat_t
			if unix.Fstat(fd, &st) != nil {
				unix.Close(fd)
				whole = false
				continue
			}
			s.fds[path], s.paths[fd], s.files[fd] = fd, path, [2]uint64{uint64(st.Dev), uint64(st.Ino)}
		}
		// Adding the event again for a descriptor that already has one replaces the events that the descriptor reports
		var ev unix.Kevent_t
		unix.SetKevent(&ev, fd, unix.EVFILT_VNODE, unix.EV_ADD|unix.EV_ENABLE|unix.EV_CLEAR)
		ev.Fflags = need
		if _, err := unix.Kevent(s.kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
			s.drop(path, fd)
			whole = false
			continue
		}
		s.notes[fd] = need
	}
	return whole
}

// same reports whether the path still leads to the file or folder that the descriptor was opened on.
func (s *sysWatch) same(fd int, path string) bool {
	var st unix.Stat_t
	return unix.Stat(path, &st) == nil && [2]uint64{uint64(st.Dev), uint64(st.Ino)} == s.files[fd]
}

// drop stops watching the path, and closing the descriptor also removes its event from the queue.
func (s *sysWatch) drop(path string, fd int) {
	unix.Close(fd)
	delete(s.fds, path)
	delete(s.paths, fd)
	delete(s.files, fd)
	delete(s.notes, fd)
}

// close wakes the reader, which then closes the queue and every descriptor.
// It writes nothing once the reader has closed them, because the pipe's descriptor number may belong to another file by then.
func (s *sysWatch) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		unix.Write(s.wake[1], []byte{0})
	}
}

// read reports each batch that has an event on a watched path, until the watch closes.
func (s *sysWatch) read() {
	events := make([]unix.Kevent_t, 32)
	for {
		n, err := unix.Kevent(s.kq, nil, events, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			s.shut()
			s.w.broke()
			return
		}
		relevant, rearm := false, false
		for _, ev := range events[:n] {
			fd := int(ev.Ident)
			if fd == s.wake[0] {
				s.shut()
				return
			}
			s.mu.Lock()
			path, known := s.paths[fd]
			_, folder := s.folders[path]
			s.mu.Unlock()
			if !known {
				continue
			}
			// A folder's event does not say which entry changed, so it counts for every name that the folder looks for
			relevant = true
			if folder || ev.Fflags&(unix.NOTE_DELETE|unix.NOTE_RENAME|unix.NOTE_REVOKE) != 0 {
				rearm = true
			}
		}
		// The watch looks for its folders and files again before the caller is told, so the caller's next look comes after they are
		// watched
		if rearm {
			s.w.rearm()
		}
		if relevant {
			s.w.tell()
		}
	}
}

// shut closes the queue, the pipe and every descriptor.
func (s *sysWatch) shut() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for path, fd := range s.fds {
		s.drop(path, fd)
	}
	unix.Close(s.kq)
	unix.Close(s.wake[0])
	unix.Close(s.wake[1])
}
