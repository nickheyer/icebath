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

// inotifyMask selects the events that a watched folder reports: entries made, removed, renamed, written or changed, and the folder
// itself removed or renamed.
// It leaves out the close after an open for writing, because a lock test opens the lock file for writing and writes nothing.
const inotifyMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_MODIFY | unix.IN_ATTRIB |
	unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR

// selfMask selects the events for a folder that is watched only because a watched folder lies below it: its own removal and renaming.
const selfMask = unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR

// nameMost is the longest entry name that inotify reports.
const nameMost = 255

// localKinds lists the file system types that only this computer writes to, so that inotify reports every change on them.
// They are ext2 to ext4, Btrfs, XFS, tmpfs, ramfs, F2FS, ZFS, bcachefs, overlayfs, JFS, ReiserFS, NILFS, eCryptfs, FAT, exFAT, both
// NTFS drivers in the kernel, SquashFS and EROFS.
// Every other type counts as one that another computer or another system may write to unseen, such as NFS, SMB, FUSE and 9P.
var localKinds = map[uint32]bool{0xEF53: true, 0x9123683E: true, 0x58465342: true, 0x01021994: true, 0x858458F6: true, 0xF2F52010: true,
	0x2FC12FC1: true, 0xCA451A4E: true, 0x794C7630: true, 0x3153464A: true, 0x52654973: true, 0x3434: true, 0xF15F: true, 0x4D44: true,
	0x2011BAB0: true, 0x5346544E: true, 0x7366746E: true, 0x73717368: true, 0xE0F5E1E2: true}

// untoldFolder reports whether a change in the folder may come without a notice, which is the case on every file system type that
// localKinds does not list.
func untoldFolder(dir string) bool {
	var st unix.Statfs_t
	return unix.Statfs(dir, &st) != nil || !localKinds[uint32(st.Type)]
}

// untoldFile reports whether a write to the file at path may come without a notice from the folder that the file's name is in.
// That happens when the file is mounted over its name and so sits on another file system than the folder, when its file system type is
// not in localKinds, and when the file has a second name that a write can go through.
// It returns false when path is a folder or a missing file, because the folder above reports both.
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

// notifier is the process's single inotify instance, which all watches share because the system allows each user only a limited number.
type notifier struct {
	file *os.File
	fd   int
	mu   sync.Mutex
	// wds maps each watched folder path to its inotify watch
	wds map[string]int
	// dirs maps each inotify watch to the folder paths that lead to its folder
	dirs map[int][]string
	// users lists the watches that share the instance
	users map[*sysWatch]bool
	// dead is true once the instance can't be read any more
	dead bool
}

// notifiers points to the instance that the next watch shares, and is nil while no watch is open.
var notifiers struct {
	sync.Mutex
	live *notifier
}

// sysWatch is one watch's part in the shared instance.
type sysWatch struct {
	w  *Watch
	in *notifier
	// want lists the folders that the watch needs, and in.mu guards it
	want map[string]*watchTarget
}

func newSysWatch(w *Watch) (*sysWatch, error) {
	notifiers.Lock()
	defer notifiers.Unlock()
	in := notifiers.live
	if in != nil {
		// A dead instance stays with the watches that it has, and a new one is opened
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
			users: map[*sysWatch]bool{}}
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

// arm watches the folders in want for this watch, and reports whether all of them are watched now.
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

// close removes this watch from the instance, and closes the instance when it was the last watch.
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
	}
}

// sync makes inotify watch exactly the folders that the instance's watches need, and reports whether every folder in want is watched.
// It asks for every folder again, because a watched path may lead to a different folder now. The caller holds in.mu.
func (in *notifier) sync(want map[string]*watchTarget) bool {
	// A folder maps to true when some watch needs its entries, and to false when it is only watched for its own removal and renaming
	wanted := map[string]bool{}
	for s := range in.users {
		for dir, target := range s.want {
			wanted[dir] = wanted[dir] || !target.self()
		}
	}
	whole := true
	for dir, entries := range wanted {
		// The mask is added to the one that the folder has, so a second path to the same folder never takes events away
		mask := uint32(selfMask | unix.IN_MASK_ADD)
		if entries {
			mask = inotifyMask | unix.IN_MASK_ADD
		}
		wd, err := unix.InotifyAddWatch(in.fd, dir, mask)
		if err != nil {
			// An earlier inotify watch on the path stays, so the other watches that need the folder still get its events.
			// A folder further up that this user may not read is skipped, because only an administrator can rename it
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
		// The path leads to a different folder now, and the earlier folder's remaining events can't be matched to the path any more,
		// so every watch that needs the path is told here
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

// forget drops the folder path, and removes its inotify watch when no other path leads to the same folder.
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

// read passes each event to the watches that need its path, until the instance closes.
func (in *notifier) read() {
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
				// The system dropped events, so every watch counts as changed and looks for its folders again
				for s := range in.users {
					tell[s], rearm[s] = true, true
				}
				continue
			}
			dirs := slices.Clone(in.dirs[wd])
			if mask&unix.IN_IGNORED != 0 {
				// The system removed the inotify watch because its folder is gone
				for _, dir := range dirs {
					delete(in.wds, dir)
				}
				delete(in.dirs, wd)
			}
			// The folders to watch may differ after the folder itself was removed or renamed, and after a folder was made, removed or
			// renamed in it
			gone := mask&(unix.IN_IGNORED|unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_UNMOUNT) != 0
			step := mask&unix.IN_ISDIR != 0 && mask&(unix.IN_CREATE|unix.IN_DELETE|unix.IN_MOVED_FROM|unix.IN_MOVED_TO) != 0
			// They may also differ after a named entry appeared, because that entry can be a link into another folder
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
		// Each watch looks for its folders again before it is told, so its caller's next look comes after the new folders are watched
		for s := range rearm {
			s.w.rearm()
		}
		for s := range tell {
			s.w.tell()
		}
	}
}

// end marks the instance as dead once it can't be read any more, and makes every remaining watch fall back to its caller's own timer.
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
