//go:build darwin || freebsd || netbsd || openbsd || dragonfly

package fsx

import (
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// vnodeNotes selects vnode kqueue events for watched directories and files (writes, growth, attribute changes, deletion, rename).
const vnodeNotes = unix.NOTE_WRITE | unix.NOTE_EXTEND | unix.NOTE_ATTRIB | unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE

// selfNotes selects vnode events for ancestor directories watched only for deletion or rename.
const selfNotes = unix.NOTE_DELETE | unix.NOTE_RENAME | unix.NOTE_REVOKE

// sysWatch monitors paths using kqueue with one descriptor per directory (and per file unless names-only mode is active).
type sysWatch struct {
	w    *Watch
	kq   int
	wake [2]int
	mu   sync.Mutex
	// fds maps path -> fd; paths maps fd -> path; files maps fd -> (device, inode).
	fds   map[string]int
	paths map[int]string
	files map[int][2]uint64
	// notes maps each descriptor to its registered kqueue filter flags.
	notes map[int]uint32
	// folders maps watched directory paths to their target filters.
	folders map[string]*watchTarget
	closed  bool
	// done is closed once the reader has returned.
	done chan struct{}
}

func newSysWatch(w *Watch) (*sysWatch, error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return nil, err
	}
	unix.CloseOnExec(kq)
	s := &sysWatch{w: w, kq: kq, fds: map[string]int{}, paths: map[int]string{}, files: map[int][2]uint64{}, notes: map[int]uint32{},
		folders: map[string]*watchTarget{}, done: make(chan struct{})}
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

// arm registers kqueue filters for want (and named files when names is false) and closes obsolete descriptors.
// It returns true if every required directory and existing file is actively watched.
func (s *sysWatch) arm(want map[string]*watchTarget, names bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.folders = want
	// Map each path to its desired kqueue vnode event mask.
	notes := map[string]uint32{}
	// files tracks non-directory file targets that may not exist yet.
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
				// Missing files are watched via their parent directory; unreadable ancestor directories only change under root.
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
		// Re-adding an already registered descriptor updates its filter flags in place.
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

// same reports whether path still resolves to the same device and inode as fd.
func (s *sysWatch) same(fd int, path string) bool {
	var st unix.Stat_t
	return unix.Stat(path, &st) == nil && [2]uint64{uint64(st.Dev), uint64(st.Ino)} == s.files[fd]
}

// drop closes fd and removes path from the kqueue tracking maps.
func (s *sysWatch) drop(path string, fd int) {
	unix.Close(fd)
	delete(s.fds, path)
	delete(s.paths, fd)
	delete(s.files, fd)
	delete(s.notes, fd)
}

// close signals the reader loop via the wake pipe to close kqueue and all descriptors.
func (s *sysWatch) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		unix.Write(s.wake[1], []byte{0})
	}
}

// wait blocks until the reader has closed the kqueue and every descriptor and returned.
func (s *sysWatch) wait() {
	<-s.done
}

// read loops over kevent batches and notifies Watch until closed or broken.
func (s *sysWatch) read() {
	defer close(s.done)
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
			// Directory events do not include entry names, so treat any directory event as relevant.
			relevant = true
			if folder || ev.Fflags&(unix.NOTE_DELETE|unix.NOTE_RENAME|unix.NOTE_REVOKE) != 0 {
				rearm = true
			}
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

// shut closes the kqueue descriptor, wake pipe, and all watched descriptors.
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
