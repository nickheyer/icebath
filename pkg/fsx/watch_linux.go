//go:build linux

package fsx

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// inotifyMask selects directory events for entries (excluding IN_CLOSE_WRITE so read-write lock checks do not trigger false events).
const inotifyMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_MODIFY | unix.IN_ATTRIB |
	unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR

// selfMask selects events for ancestor directories watched only for deletion or rename.
const selfMask = unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR

// nameMost is the maximum entry filename length returned by inotify.
const nameMost = 255

// localKind reports whether kind is a Linux filesystem magic number with reliable local inotify delivery
// (ext2-4, Btrfs, XFS, tmpfs, ramfs, F2FS, ZFS, bcachefs, overlayfs, JFS, ReiserFS, NILFS, eCryptfs, FAT, exFAT, NTFS, SquashFS, EROFS).
func localKind(kind uint32) bool {
	switch kind {
	case 0xEF53, 0x9123683E, 0x58465342, 0x01021994, 0x858458F6, 0xF2F52010, 0x2FC12FC1, 0xCA451A4E, 0x794C7630, 0x3153464A, 0x52654973,
		0x3434, 0xF15F, 0x4D44, 0x2011BAB0, 0x5346544E, 0x7366746E, 0x73717368, 0xE0F5E1E2:
		return true
	}
	return false
}

// untoldFolder reports whether dir resides on a filesystem that localKind refuses, where remote or external edits may bypass inotify.
func untoldFolder(dir string) bool {
	var st unix.Statfs_t
	return unix.Statfs(dir, &st) != nil || !localKind(uint32(st.Type))
}

// untoldFile reports whether path may receive modifications missed by its parent directory's watch
// (bind-mounted file, non-local filesystem, or hard-linked file). Returns false for directories or missing paths.
func untoldFile(path string) bool {
	full, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	var file, dir unix.Stat_t
	if unix.Stat(full, &file) != nil || file.Mode&unix.S_IFMT == unix.S_IFDIR {
		return false
	}
	if unix.Stat(filepath.Dir(full), &dir) != nil {
		return true
	}
	return file.Dev != dir.Dev || file.Nlink > 1 || untoldFolder(full)
}

// notifier is the process-wide shared inotify instance used to stay within per-user inotify limits.
type notifier struct {
	file *os.File
	fd   int
	mu   sync.Mutex
	// wds maps watched directory path -> inotify watch descriptor.
	wds map[string]int
	// dirs maps inotify watch descriptor -> associated directory paths.
	dirs map[int][]string
	// users tracks active sysWatch subscribers sharing this instance.
	users map[*sysWatch]bool
	// dead is true after the inotify descriptor closes or errors.
	dead bool
	// done is closed once the reader has returned.
	done chan struct{}
}

// notifiers tracks the current shared inotify instance while at least one watch is open.
var notifiers struct {
	sync.Mutex
	live *notifier
}

// sysWatch represents one Watch subscription on the shared inotify instance.
type sysWatch struct {
	w  *Watch
	in *notifier
	// want maps required directory paths to target filters, guarded by in.mu.
	want map[string]*watchTarget
	// ended is the end of the instance's reader, set by the close that closed the instance as its last subscriber.
	ended chan struct{}
}

func newSysWatch(w *Watch) (*sysWatch, error) {
	notifiers.Lock()
	defer notifiers.Unlock()
	in := notifiers.live
	if in != nil {
		// Leave a dead instance to its remaining subscribers and open a fresh one.
		in.mu.Lock()
		dead := in.dead
		in.mu.Unlock()
		if dead {
			in = nil
		}
	}
	if in == nil {
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		if err != nil {
			return nil, err
		}
		in = &notifier{file: os.NewFile(uintptr(fd), "inotify"), fd: fd, wds: map[string]int{}, dirs: map[int][]string{},
			users: map[*sysWatch]bool{}, done: make(chan struct{})}
		notifiers.live = in
		go in.read()
	}
	s := &sysWatch{w: w, in: in}
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.dead {
		return nil, os.ErrClosed
	}
	in.users[s] = true
	return s, nil
}

// arm updates this subscription's directory watches and reports whether all targets in want are watched.
func (s *sysWatch) arm(want map[string]*watchTarget, _ bool) bool {
	in := s.in
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.dead || !in.users[s] {
		return false
	}
	s.want = want
	return in.sync(want)
}

// close detaches this watch from the shared instance and closes the instance if no subscribers remain.
func (s *sysWatch) close() {
	in := s.in
	notifiers.Lock()
	in.mu.Lock()
	delete(in.users, s)
	s.want = nil
	last := len(in.users) == 0
	if !last && !in.dead {
		in.sync(nil)
	}
	in.mu.Unlock()
	if last && notifiers.live == in {
		notifiers.live = nil
	}
	notifiers.Unlock()
	if last {
		in.file.Close()
		s.ended = in.done
	}
}

// wait blocks until the reader of the instance has returned, when close closed the instance as its last subscriber. A reader that still
// serves other subscribers is theirs, and nothing waits for it.
func (s *sysWatch) wait() {
	if s.ended != nil {
		<-s.ended
	}
}

// sync reconciles active inotify watches with all subscribers' targets, returning true if every directory in want succeeded.
// Callers must hold in.mu.
func (in *notifier) sync(want map[string]*watchTarget) bool {
	// true when at least one subscriber watches directory entries; false for self-only watches.
	wanted := map[string]bool{}
	for s := range in.users {
		for dir, target := range s.want {
			wanted[dir] = wanted[dir] || !target.self()
		}
	}
	whole := true
	for dir, entries := range wanted {
		// IN_MASK_ADD preserves broader masks when multiple paths resolve to the same directory.
		mask := uint32(selfMask | unix.IN_MASK_ADD)
		if entries {
			mask = inotifyMask | unix.IN_MASK_ADD
		}
		wd, err := unix.InotifyAddWatch(in.fd, dir, mask)
		if err != nil {
			// Skip unreadable ancestor directories (only changeable by root) while flagging other failures.
			if target, mine := want[dir]; mine && !(target.self() && err == unix.EACCES) {
				whole = false
			}
			continue
		}
		was, known := in.wds[dir]
		if known && was == wd {
			continue
		}
		in.forget(dir)
		in.wds[dir] = wd
		in.dirs[wd] = append(in.dirs[wd], dir)
		if !known {
			continue
		}
		// dir now resolves to a new inode/wd; wake affected subscribers immediately.
		for s := range in.users {
			if s.want[dir] != nil {
				s.w.tell()
			}
		}
	}
	for dir := range in.wds {
		if _, ok := wanted[dir]; !ok {
			in.forget(dir)
		}
	}
	return whole
}

// forget unregisters dir and removes its inotify watch descriptor if no other watched path uses it.
func (in *notifier) forget(dir string) {
	wd, ok := in.wds[dir]
	if !ok {
		return
	}
	delete(in.wds, dir)
	if left := slices.DeleteFunc(in.dirs[wd], func(other string) bool { return other == dir }); len(left) > 0 {
		in.dirs[wd] = left
		return
	}
	delete(in.dirs, wd)
	unix.InotifyRmWatch(in.fd, uint32(wd))
}

// read dispatches inotify event batches to matching subscribers until the instance closes.
func (in *notifier) read() {
	defer close(in.done)
	buf := make([]byte, 64*(unix.SizeofInotifyEvent+nameMost+1))
	for {
		n, err := in.file.Read(buf)
		if err != nil {
			in.end()
			return
		}
		tell, rearm := map[*sysWatch]bool{}, map[*sysWatch]bool{}
		in.mu.Lock()
		for at := 0; at+unix.SizeofInotifyEvent <= n; {
			wd := int(int32(binary.NativeEndian.Uint32(buf[at:])))
			mask := binary.NativeEndian.Uint32(buf[at+4:])
			size := int(binary.NativeEndian.Uint32(buf[at+12:]))
			name := ""
			if start := at + unix.SizeofInotifyEvent; size > 0 && start+size <= n {
				name = strings.TrimRight(string(buf[start:start+size]), "\x00")
			}
			at += unix.SizeofInotifyEvent + size
			if mask&unix.IN_Q_OVERFLOW != 0 {
				// Queue overflow dropped events; rearm and notify all subscribers.
				for s := range in.users {
					tell[s], rearm[s] = true, true
				}
				continue
			}
			dirs := slices.Clone(in.dirs[wd])
			if mask&unix.IN_IGNORED != 0 {
				// Kernel removed the watch (usually because the directory was deleted).
				for _, dir := range dirs {
					delete(in.wds, dir)
				}
				delete(in.dirs, wd)
			}
			// Rearm when the watched directory disappears or a subdirectory is created, removed, or renamed.
			gone := mask&(unix.IN_IGNORED|unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0
			step := mask&unix.IN_ISDIR != 0 && mask&(unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVED_FROM|unix.IN_MOVED_TO) != 0
			// Also rearm if a watched entry appears, since it may be a symlink to another directory.
			came := mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0
			for _, dir := range dirs {
				for s := range in.users {
					target := s.want[dir]
					if target == nil || !gone && !target.wants(name) {
						continue
					}
					tell[s] = true
					if gone || step || came && target.names[name] {
						rearm[s] = true
					}
				}
			}
		}
		in.mu.Unlock()
		// Rearm before signaling callers so subsequent checks see updated watches.
		for s := range rearm {
			s.w.rearm()
		}
		for s := range tell {
			s.w.tell()
		}
	}
}

// end marks the shared instance dead and wakes all subscribers to fall back to polling.
func (in *notifier) end() {
	in.mu.Lock()
	in.dead = true
	users := make([]*sysWatch, 0, len(in.users))
	for s := range in.users {
		users = append(users, s)
	}
	in.mu.Unlock()
	notifiers.Lock()
	if notifiers.live == in {
		notifiers.live = nil
	}
	notifiers.Unlock()
	in.file.Close()
	for _, s := range users {
		s.w.broke()
	}
}
