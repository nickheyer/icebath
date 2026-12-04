// Package running keeps a record of each icebath process using a settings folder: what it is, its windows and their profiles, and the
// programs it started. A process holds its record's lock for its whole life, so a held lock means the process runs. A lock nobody holds
// means it ended only once its system says so too, or, for a process of another computer, once the lock stayed free for lockWait: a
// lock file deleted by hand, or one being made, is not held either
package running

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// lockMend is the longest pause between two looks that a process takes at its own lock file through its path. The looks run while the
// process owns something that another process would take over once it read as ended: a window, a program that it started, a session, or
// an act on a profile.
// A look restores a lock file that someone deleted by hand, even when the file system caches the folder for a while.
// When the file's watch is trusted (look), the look happens right after the file changes and the pause does not apply.
const lockMend = 2 * time.Second

// How long a process this one can't ask its system about may leave its lock free before it counts as ended: three times lockMend, so a
// living process had its look, the moment to make and lock the file, and a look of the watcher (lockLook) to spare twice over
const lockWait = 3 * lockMend

// Pause between the looks at such a lock while it is watched
const lockLook = 250 * time.Millisecond

// How long the files of a process of another computer that ended are left for the processes of that computer to find and tell of
const endedKept = 30 * 24 * time.Hour

// Length of the part of a key that names the place its process runs in: half for the computer, half for the boot
const placeLen = 16

// Ending of the name a lock file has while it is made and locked, before it takes its place, and of the name of the file through which
// a process that can't ask the system about another asks that one to show its lock again
const (
	bornEnding = ".lock.new"
	askEnding  = ".ask"
)

// Folder of the records in the settings folder
const folder = "processes"

// Folder of the records of processes that ended without closing them, until a process reads them
const endedFolder = "ended"

// File of the long-lived programs whose icebath ended while they still ran
const orphansFile = "orphans.json"

// What a process is: a terminal running the app, icebath server, or a command run once
const (
	AsWindow  = "window"
	AsServer  = "server"
	AsCommand = "command"
)

// One window a process hosts and the profile it is on now
type Window struct {
	ID      string `json:"id"`
	Profile string `json:"profile"`
}

// One long-lived program a process started
type Child struct {
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	// Start time of the program as the system reads it, which tells it from a later program given the same pid. Zero when unknown
	Start int64 `json:"start_ticks,omitempty"`
	// Boot of the computer it started in, empty where the system names none
	Boot    string `json:"boot,omitempty"`
	Purpose string `json:"purpose"`
	Profile string `json:"profile"`
	// First words of its command line
	Argv string `json:"argv,omitempty"`
	// Key of the process that started it
	Spawner string `json:"spawner,omitempty"`
}

// One icebath process as its record says
type Process struct {
	// Key NewKey made for it, the key of its presence record too
	Key     string    `json:"key"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	// Boot of the computer it runs in, empty where the system names none
	Boot    string `json:"boot,omitempty"`
	Host    string `json:"host"`
	Purpose string `json:"purpose"`
	// Install of its program, the program and the version it runs
	Install string `json:"install"`
	Program string `json:"program"`
	Version string `json:"version,omitempty"`
	// Profile the process started on
	Start string `json:"start_profile,omitempty"`
	// Key of the icebath process whose program started this one, empty for none
	Spawner  string   `json:"spawner,omitempty"`
	Windows  []Window `json:"windows"`
	Children []Child  `json:"children"`
	// Number of the last act on a profile in the settings folder's journal this process stopped its work for
	Acked int64 `json:"acked,omitempty"`
	// When a process found it ended without closing its record. Zero while it runs
	Found time.Time `json:"found,omitzero"`
}

// Profiles the windows of the process are on, each once
func (p Process) Profiles() []string {
	var out []string
	for _, w := range p.Windows {
		if w.Profile != "" && !slices.Contains(out, w.Profile) {
			out = append(out, w.Profile)
		}
	}
	return out
}

// This process's record, which it holds the lock of until Close
type Self struct {
	dir     string
	mu      sync.Mutex
	process Process
	// The lock file as this process holds it, and what it was when it was locked, which a file put under its name by hand is not
	lock *os.File
	held os.FileInfo
	// Whether the file system told that the lock file had a name when it was locked (fsx.Linked). One that counts no names tells
	// nothing by saying a file has none
	counted bool
	closed  bool
	// What this process has that another would take from it once it read as ended, by name, besides its windows and the programs it
	// started, which its record holds. And the end of the looks at its lock file, nil while it has none of them
	kept  map[string]bool
	looks chan struct{}
}

// Keys of this process's own records, always live. Keys found dead, which stay dead. Keys of processes this one can't ask its system
// about whose lock nobody held for lockWait, dead until their lock is found held. And the number of the watch on each such key whose
// lock is watched now, out of the watches started so far
var known struct {
	sync.Mutex
	own     map[string]bool
	dead    map[string]bool
	lapsed  map[string]bool
	unheld  map[string]int
	watches int
}

// Place this process runs in, worked out once, and whether its system names the computer, which tells it from another of the same name
var here struct {
	once    sync.Once
	place   string
	machine bool
}

// Place this process runs in, as a key carries it, in two halves: the computer, by its name, by what its system names it and by what
// its pids are of. And the boot it is in. A pid names one process only among those of one place
func place() string {
	here.once.Do(func() {
		host, _ := os.Hostname()
		machine := machineID()
		computer := sha256.Sum256([]byte(host + "\x00" + machine + "\x00" + pidSpace()))
		boot := sha256.Sum256([]byte(bootID()))
		here.place = hex.EncodeToString(computer[:placeLen/4]) + hex.EncodeToString(boot[:placeLen/4])
		here.machine = machine != ""
	})
	return here.place
}

// Whether the place a key carries is of this computer, in this boot or an earlier one
func local(where string) bool {
	return len(where) == placeLen && where[:placeLen/2] == place()[:placeLen/2]
}

// New key of a process: its pid, the moment it was made in nanoseconds, eight random hex digits, the start time of the process as its
// system reads it (zero when it tells none) and the place it runs in. No two processes alive at one moment share a pid, and a later
// process given the pid again starts at a later moment, so a key once found dead never names a live process. The pid, the start time and
// the place let another process of that place ask the system whether this one still runs
func NewKey() string {
	var suffix [4]byte
	rand.Read(suffix[:])
	start, ok := proc.StartTime(os.Getpid())
	// Ticks counted from the boot name no process where the boot has no name
	if !ok || start < 0 || (runtime.GOOS == "linux" || runtime.GOOS == "android") && bootID() == "" {
		start = 0
	}
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + hex.EncodeToString(suffix[:]) + "-" +
		strconv.FormatInt(start, 36) + "-" + place()
}

// What a key says of the process that made it: its pid, its start time (zero when its system told none) and its place. A key NewKey did
// not make says nothing
func named(key string) (pid int, start int64, where string, ok bool) {
	parts := strings.Split(key, "-")
	if len(parts) != 5 || len(parts[4]) != placeLen {
		return 0, 0, "", false
	}
	pid, err := strconv.Atoi(parts[0])
	if err != nil || pid <= 0 {
		return 0, 0, "", false
	}
	if start, err = strconv.ParseInt(parts[3], 36, 64); err != nil || start < 0 {
		return 0, 0, "", false
	}
	return pid, start, parts[4], true
}

func recordPath(dir, key string) string {
	return filepath.Join(dir, folder, key+".json")
}

func lockPath(dir, key string) string {
	return filepath.Join(dir, folder, key+".lock")
}

func bornPath(dir, key string) string {
	return filepath.Join(dir, folder, key+bornEnding)
}

func askPath(dir, key string) string {
	return filepath.Join(dir, folder, key+askEnding)
}

// Whether the text can be the key of a record, so it can name a file
func shaped(key string) bool {
	return key != "" && !strings.ContainsAny(key, `/\.`) && len(key) <= 64
}

// Boot of this computer, empty where the system names none
func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return bootSession()
	}
	return strings.TrimSpace(string(data))
}

// Writes this process's record and holds its lock until Close, filling in an empty key, pid, start, boot and host. A process whose record
// can't be written must not own sessions
func Join(dir string, p Process) (*Self, error) {
	p.Key = cmp.Or(p.Key, NewKey())
	// A key says which process made it, so another process can ask the system of it when its lock file is gone
	if _, _, _, told := named(p.Key); !told || !shaped(p.Key) {
		return nil, errors.New("the key " + strconv.Quote(p.Key) + " is not a valid record key")
	}
	if p.PID == 0 {
		p.PID = os.Getpid()
	}
	if p.Started.IsZero() {
		p.Started = time.Now()
	}
	p.Boot = cmp.Or(p.Boot, bootID())
	if p.Host == "" {
		p.Host, _ = os.Hostname()
	}
	// The folder is private like the other folders of the settings folder, whose mode decides who may use it
	if err := os.MkdirAll(filepath.Join(dir, folder), 0o700); err != nil {
		return nil, err
	}
	lock, held, err := locked(lockPath(dir, p.Key), 20)
	if err != nil {
		return nil, err
	}
	s := &Self{dir: dir, process: p, lock: lock, held: held, counted: fsx.Linked(lock)}
	if err := s.write(p); err != nil {
		lock.Close()
		os.Remove(lockPath(dir, p.Key))
		return nil, err
	}
	known.Lock()
	if known.own == nil {
		known.own = map[string]bool{}
	}
	known.own[p.Key] = true
	known.Unlock()
	return s, nil
}

// Makes the lock file at path, which must not be there, and takes its lock: the file as this process holds it and what it is. Another
// process tests the lock for a moment as it asks whether this one runs, so a lock found held is tried again that many times, a moment
// apart. A file at the path is never opened (fsx.NewLocked)
func locked(path string, again int) (*os.File, os.FileInfo, error) {
	for tries := 0; ; tries++ {
		lock, free, err := fsx.NewLocked(path)
		if err != nil {
			return nil, nil, err
		}
		if !free {
			if tries >= again {
				return nil, nil, errors.New("another process holds the lock file " + path)
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		held, err := lock.Stat()
		if err == nil {
			// Every process let into the folder opens the lock file to test it, whatever umask made it
			err = os.Chmod(path, 0o644)
		}
		if err != nil {
			lock.Close()
			os.Remove(path)
			return nil, nil, err
		}
		return lock, held, nil
	}
}

// Writes the record as it stands. Others read it, so it is not private
func (s *Self) write(p Process) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(recordPath(s.dir, p.Key), append(data, '\n'), 0o644)
}

// Key of this process's record
func (s *Self) Key() string {
	if s == nil {
		return ""
	}
	return s.process.Key
}

// Settings folder of the record
func (s *Self) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// This process as its record says now
func (s *Self) Process() Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.process)
}

// Changes this process's record and writes it again. The key, pid and start stay as they are whatever change does
func (s *Self) Update(change func(*Process)) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.mend(false)
	next := clone(s.process)
	change(&next)
	next.Key, next.PID, next.Started = s.process.Key, s.process.PID, s.process.Started
	if err := s.write(next); err != nil {
		return err
	}
	s.process = next
	// A first window or program starts the looks at the lock file, the last one gone ends them
	s.guard()
	return nil
}

// Says whether this process has the thing named, which another process would take from it once it read as ended: a session it owns,
// an act on a profile under way. While it has any, or a window or a program it started, it looks at its lock file every lockMend
func (s *Self) Keep(what string, has bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if has {
		if s.kept == nil {
			s.kept = map[string]bool{}
		}
		s.kept[what] = true
	} else {
		delete(s.kept, what)
	}
	s.guard()
}

// Starts the looks at the lock file when this process has something to keep and none run, and ends them when it has nothing, the
// record's mutex held
func (s *Self) guard() {
	wanted := !s.closed && (len(s.kept) > 0 || len(s.process.Windows) > 0 || len(s.process.Children) > 0)
	switch {
	case wanted && s.looks == nil:
		s.looks = make(chan struct{})
		go s.look(s.looks)
	case !wanted && s.looks != nil:
		close(s.looks)
		s.looks = nil
	}
}

// look checks the lock file through its path right away and again until done closes, and restores anything that is missing.
// It checks again when the system reports that this process's lock, record or ask file was made, replaced or removed.
// That watch is an fsx.NewNameWatch, which never opens those files.
// It also checks every lockMend unless the watch is trusted (fsx.Watch.Trusted). That covers a share that another computer writes to, a
// folder that could not be watched, and a system where the watch has not passed its proof in this process.
// Other processes rely on a check within lockMend.
func (s *Self) look(done chan struct{}) {
	key := s.process.Key
	watch := fsx.NewNameWatch(lockPath(s.dir, key), recordPath(s.dir, key), askPath(s.dir, key))
	defer watch.Close()
	for {
		s.mu.Lock()
		// The looks may have ended while this one waited for the mutex
		if s.looks == done {
			s.mend(true)
		}
		s.mu.Unlock()
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(lockMend)
			tick = timer.C
		}
		stopped := false
		select {
		case <-done:
			stopped = true
		case <-watch.Changed():
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if stopped {
			return
		}
	}
}

// Puts back the lock file or the record when one was deleted while the process runs, so other processes still find it live
func (s *Self) Mend() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.mend(false)
	}
}

// Whether the name of this process's lock file leads to the file the process holds, and whether the look could tell. The name is looked
// at and compared with the file as it was locked. The lock file is never opened a second time, as closing a second handle of a file
// lets the lock of the first go on some network file systems. Where sure, the folder is opened first: a file system that keeps what
// it knows of a folder for a while looks at the folder again when it is opened, and answers the look at the name from that
func (s *Self) placed(path string, sure bool) (own, told bool) {
	if sure {
		if d, err := os.Open(filepath.Dir(path)); err == nil {
			d.Close()
		}
	}
	now, err := os.Lstat(path)
	switch {
	case err == nil:
		return s.held != nil && os.SameFile(s.held, now), true
	case errors.Is(err, fs.ErrNotExist):
		return false, true
	}
	return false, false
}

// Whether a file is at the path, asked through an open of it, and whether that could be told. A file system asks its server when a
// file is opened, whatever it kept of the name
func opens(path string) (there, told bool) {
	f, err := os.Open(path)
	if err == nil {
		f.Close()
		return true, true
	}
	return false, errors.Is(err, fs.ErrNotExist)
}

// Mend with the record's mutex held. Where sure, the looks get past what a file system keeps of the folder for a while, and a process
// of another place that asked this one to show its lock again is answered
func (s *Self) mend(sure bool) {
	key := s.process.Key
	path, record, ask := lockPath(s.dir, key), recordPath(s.dir, key), askPath(s.dir, key)
	own, told := s.placed(path, sure)
	written, asked, unlinked := fsx.Exists(record), false, false
	if sure {
		if there, answered := opens(record); answered {
			written = there
		}
		asked, _ = opens(ask)
		// The file itself is asked whether it still has a name, through the handle that holds its lock: that goes past whatever a file
		// system keeps of names
		unlinked = s.lock != nil && s.counted && !fsx.Linked(s.lock)
	}
	// The lock file is put in its place again when its name is gone or leads to another file, and, as what this process knows of the name
	// may be older than the name, when the file has no name left, its record went or a process of another place does not see the lock
	// held
	if told && !own || unlinked || sure && !written || asked {
		s.remake(path)
	}
	if !written {
		s.write(s.process)
		s.unbury()
	}
	if asked {
		os.Remove(ask)
	}
}

// Puts a lock file this process holds in the place of the name. It is made and locked under another name and moved over, so the name
// never leads to a lock nobody holds. The file held before, which the name no longer leads to, is let go after
func (s *Self) remake(path string) {
	// A folder deleted with it is made private again, as Join makes it
	os.MkdirAll(filepath.Dir(path), 0o700)
	born := bornPath(s.dir, s.process.Key)
	os.Remove(born)
	lock, held, err := locked(born, 0)
	if err != nil {
		// Where no file can be made now, the lock this process holds is kept as it is
		return
	}
	if os.Rename(born, path) != nil {
		// Where a file a handle holds can't be moved, as on Windows, the name is cleared and the file made there. The file held before is
		// let go first, as a share may keep a deleted file's name while a handle holds the file
		lock.Close()
		os.Remove(born)
		if s.lock != nil {
			s.lock.Close()
			s.lock, s.held = nil, nil
		}
		os.Remove(path)
		if lock, held, err = locked(path, 0); err != nil {
			return
		}
	}
	if s.lock != nil {
		s.lock.Close()
	}
	s.lock, s.held, s.counted = lock, held, fsx.Linked(lock)
}

// Takes back what a process that took this one for ended kept of it: its record among the ended ones and its programs among the orphans
func (s *Self) unbury() {
	os.Remove(filepath.Join(s.dir, folder, endedFolder, s.process.Key+".json"))
	if mine := s.process.Children; len(mine) > 0 {
		PruneOrphans(s.dir, func(c Child) bool {
			return !slices.ContainsFunc(mine, func(m Child) bool { return m.PID == c.PID && m.Start == c.Start })
		})
	}
}

// Removes the record and releases its lock, moving children still running to the orphans list. Closing again does nothing
func (s *Self) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.guard()
	err := adopt(s.dir, s.process.Children)
	if removed := os.Remove(recordPath(s.dir, s.process.Key)); removed != nil && !errors.Is(removed, fs.ErrNotExist) {
		err = errors.Join(err, removed)
	}
	if s.lock != nil {
		s.lock.Close()
	}
	os.Remove(lockPath(s.dir, s.process.Key))
	os.Remove(bornPath(s.dir, s.process.Key))
	os.Remove(askPath(s.dir, s.process.Key))
	known.Lock()
	delete(known.own, s.process.Key)
	if known.dead == nil {
		known.dead = map[string]bool{}
	}
	known.dead[s.process.Key] = true
	known.Unlock()
	return err
}

// Copy of a record whose lists change nothing of the one copied
func clone(p Process) Process {
	p.Windows = slices.Clone(p.Windows)
	p.Children = slices.Clone(p.Children)
	return p
}

// Whether the process of the key still runs. A dead process's record moves to the ended ones
func Live(dir, key string) bool {
	if !shaped(key) {
		return false
	}
	known.Lock()
	own, dead, lapsed := known.own[key], known.dead[key], known.lapsed[key]
	known.Unlock()
	switch {
	case own:
		return true
	case dead:
		return false
	}
	held, err := holds(dir, key, lapsed)
	if err != nil {
		// A lock that can't be tested can't prove its process gone
		return true
	}
	if held {
		// Its process holds the lock: a watch of it ends here, and a key that lapsed is live again
		known.Lock()
		delete(known.unheld, key)
		delete(known.lapsed, key)
		known.Unlock()
		return true
	}
	if lapsed {
		return false
	}
	gone, sure := ended(dir, key)
	if !gone {
		return true
	}
	if sure {
		bury(key, 0)
	} else {
		bury(key, -1)
	}
	reap(dir, key)
	return false
}

// Whether a process holds the lock of the key now. Where sure, the folder is opened first: a file system that keeps what it knows of a
// folder for a while asks its server what changed there when the folder is opened, so a lock file put back since the last look is found
func holds(dir, key string, sure bool) (bool, error) {
	if sure {
		if f, err := os.Open(filepath.Join(dir, folder)); err == nil {
			f.Close()
		}
	}
	return fsx.Locked(lockPath(dir, key))
}

// Keeps the key as one found dead: for good when the system was asked about its very process (watch zero). Else until its lock is found
// held, as nothing but the lock speaks for it then, and for a watch (above zero) only while that watch is still the one on its lock.
// Whether it was kept
func bury(key string, watch int) bool {
	known.Lock()
	defer known.Unlock()
	if watch == 0 {
		if known.dead == nil {
			known.dead = map[string]bool{}
		}
		known.dead[key] = true
		delete(known.unheld, key)
		return true
	}
	if watch > 0 && known.unheld[key] != watch {
		return false
	}
	if known.lapsed == nil {
		known.lapsed = map[string]bool{}
	}
	known.lapsed[key] = true
	delete(known.unheld, key)
	return true
}

// Whether the process of a key whose lock nobody holds has ended. Its lock is free once it ended, but also while its lock file is
// deleted by hand, or made and not yet locked, so the lock alone can't tell. The system of a process of this place tells: it ended when
// no process has its pid, or one that started at another time. A process this one can't ask its system about, as one of another
// computer, counts as running while its lock is watched for lockWait, and await settles it. A process of an earlier boot of this
// computer ended with that boot. A key no process made is of none. And whether the system was asked about the very process, which
// alone makes its end sure for good
func ended(dir, key string) (gone, sure bool) {
	pid, start, where, ok := named(key)
	if !ok {
		return true, true
	}
	switch {
	case where == place() && start != 0:
		if runs, told := proc.Fares(pid, start); told {
			return !runs, true
		}
	case where != place() && local(where) && here.machine:
		return true, false
	}
	known.Lock()
	defer known.Unlock()
	if known.unheld[key] == 0 {
		if known.unheld == nil {
			known.unheld = map[string]int{}
		}
		known.watches++
		known.unheld[key] = known.watches
		go await(dir, key, known.watches)
	}
	return false, false
}

// Whether what a process left under the key may go untold, asked once a watch found its lock held at no look: its lock file is there,
// which a living process holds from the moment it is in place, and neither it nor the record was written for as long as the files of
// a process that ended are kept for the processes of its own computer to find. A record with no lock file is of a process whose lock
// file was deleted by hand, which may run, and stays
func old(dir, key string) bool {
	lock, err := os.Lstat(lockPath(dir, key))
	if err != nil || time.Since(lock.ModTime()) < endedKept {
		return false
	}
	record, err := os.Lstat(recordPath(dir, key))
	return err != nil || time.Since(record.ModTime()) >= endedKept
}

// Tests the lock of a key for lockWait. The process is asked through a file to show its lock again: a living process that has anything
// to lose looks every lockMend, puts a lost lock file back and answers the asking, so a lock nobody held at any look is of a process
// that ended, or of one with nothing to lose, which is live again once its lock is found held. The watch ends at once when the lock is
// found held, here or by Live. Only a process of this computer is told of as ended and has its programs kept as orphans (reap): what
// one of another computer left is for the processes of that computer, and is removed here untold once it is old
func await(dir, key string, watch int) {
	ask := askPath(dir, key)
	os.WriteFile(ask, nil, 0o644)
	defer os.Remove(ask)
	for until := time.Now().Add(lockWait); time.Now().Before(until); {
		time.Sleep(lockLook)
		known.Lock()
		watched := known.unheld[key] == watch
		known.Unlock()
		if !watched {
			return
		}
		if held, err := holds(dir, key, true); err != nil || held {
			known.Lock()
			if known.unheld[key] == watch {
				delete(known.unheld, key)
			}
			known.Unlock()
			return
		}
	}
	if !bury(key, watch) {
		return
	}
	switch _, _, where, _ := named(key); {
	case local(where):
		reap(dir, key)
	case old(dir, key):
		os.Remove(recordPath(dir, key))
		os.Remove(lockPath(dir, key))
		os.Remove(bornPath(dir, key))
	}
}

// Record of the live process of the key
func Find(dir, key string) (Process, bool) {
	if !Live(dir, key) {
		return Process{}, false
	}
	p, ok := read(recordPath(dir, key))
	return p, ok
}

// Stamp of the records of the settings folder, one look at their folder: every record is added, written again and removed whole in its
// place there, so the stamp changes as a process comes, changes what its record says or goes. A process that ends without removing its
// record changes nothing here, so whoever waits on that process tests its lock. And whether the folder was settled then (fsx.Settled): a
// look taken while it was not is taken again, as two records written within one tick of the folder's times can leave the stamp as it was
func Settled(dir string) (string, bool) {
	return fsx.Settled(Folder(dir))
}

// Folder returns the folder of the records of the processes of the settings folder, which a watch of them watches.
func Folder(dir string) string {
	return filepath.Join(dir, folder)
}

// Whether the settings folder keeps long-lived programs whose icebath ended, some of which may still run: one look at the size of the
// file of them, which holds no program while it holds an empty list or none
func Orphaned(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, folder, orphansFile))
	return err == nil && info.Size() > int64(len("null\n"))
}

// Live processes of the settings folder, oldest first. Records of dead ones move to the ended ones
func List(dir string) []Process {
	entries, err := os.ReadDir(filepath.Join(dir, folder))
	if err != nil {
		return nil
	}
	var out []Process
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() || key == strings.TrimSuffix(orphansFile, ".json") || !shaped(key) {
			continue
		}
		if !Live(dir, key) {
			continue
		}
		if p, ok := read(recordPath(dir, key)); ok {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b Process) int { return a.Started.Compare(b.Started) })
	return out
}

// Keys of the live processes of the settings folder, one whose record or lock file was deleted by hand included
func Keys(dir string) []string {
	entries, err := os.ReadDir(filepath.Join(dir, folder))
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			key, ok = strings.CutSuffix(entry.Name(), ".lock")
		}
		if !ok || key == strings.TrimSuffix(orphansFile, ".json") || !shaped(key) || slices.Contains(out, key) {
			continue
		}
		if Live(dir, key) {
			out = append(out, key)
		}
	}
	return out
}

// Record at the path, false when it is missing or does not read
func read(path string) (Process, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Process{}, false
	}
	var p Process
	if json.Unmarshal(data, &p) != nil || p.Key == "" {
		return Process{}, false
	}
	return p, true
}

// Moves a dead process's record to the ended ones and its children to the orphans, and removes its lock file
func reap(dir, key string) {
	path := recordPath(dir, key)
	p, ok := read(path)
	if ok {
		p.Found = time.Now()
		if data, err := json.MarshalIndent(p, "", "  "); err == nil {
			fsx.Write(filepath.Join(dir, folder, endedFolder, key+".json"), append(data, '\n'), 0o644)
		}
		adopt(dir, p.Children)
	}
	os.Remove(path)
	os.Remove(lockPath(dir, key))
	os.Remove(bornPath(dir, key))
	os.Remove(askPath(dir, key))
}

// Processes that ended without closing their record. Each is returned to one caller once, then removed
func Ended(dir string) []Process {
	ended := filepath.Join(dir, folder, endedFolder)
	// Records of processes gone are moved here as they are found
	List(dir)
	entries, err := os.ReadDir(ended)
	if err != nil {
		return nil
	}
	var out []Process
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(ended, entry.Name())
		p, ok := read(path)
		// Only the caller that removes the record tells of it
		if os.Remove(path) != nil || !ok {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.Started.Compare(b.Started) })
	return out
}

// Adds the children to the orphans of the settings folder
func adopt(dir string, children []Child) error {
	if len(children) == 0 {
		return nil
	}
	return fsx.UpdateJSON(filepath.Join(dir, folder, orphansFile), 0o644, func(kept *[]Child) error {
		for _, child := range children {
			if !slices.ContainsFunc(*kept, func(c Child) bool { return c.PID == child.PID && c.Start == child.Start }) {
				*kept = append(*kept, child)
			}
		}
		return nil
	})
}

// Long-lived programs whose icebath ended while they still ran, as last kept. Some may have ended since
func Orphans(dir string) []Child {
	kept, _ := fsx.ReadJSON[[]Child](filepath.Join(dir, folder, orphansFile))
	return kept
}

// Keeps of the orphans only those keep says still run
func PruneOrphans(dir string, keep func(Child) bool) error {
	path := filepath.Join(dir, folder, orphansFile)
	if !fsx.Exists(path) {
		return nil
	}
	return fsx.UpdateJSON(path, 0o644, func(kept *[]Child) error {
		*kept = slices.DeleteFunc(*kept, func(c Child) bool { return !keep(c) })
		return nil
	})
}
