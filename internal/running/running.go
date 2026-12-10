// Package running keeps a record for each icebath process that uses a settings folder: what the process is, its windows and their
// profiles, and the programs it started. A process holds the lock on its record for its whole life, so a held lock means that the
// process runs. A free lock means that the process ended only when its system confirms the end too. For a process on another computer,
// the lock must stay free for lockWait, because a lock file deleted by hand, or a lock file still being made, is not held either
package running

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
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

// lockMend is the maximum pause between two checks that a process makes on its own lock file through the file path. The checks run while
// the process owns something that another process takes over once the owner counts as ended: a window, a program it started, a session,
// or an act on a profile. A check restores a lock file that someone deleted by hand, even when the file system caches the folder for a
// while. When the watch on the file is trusted (look), the check happens right after the file changes, and the pause does not apply
const lockMend = 2 * time.Second

// lockWait is how long a lock may stay free before its process counts as ended when the system cannot confirm the end. It is three
// times lockMend, so a living process has time for its own check, for making and locking the file, and for one watcher check
// (lockLook), twice over
const lockWait = 3 * lockMend

// lockLook is the pause between two checks on a free lock while a watcher watches it
const lockLook = 250 * time.Millisecond

// endedKept is how long an ended process from another computer keeps its record and lock files here, so the processes on that computer
// find them and report the end
const endedKept = 30 * 24 * time.Hour

// placeLen is the length of the key part that identifies where a process runs: half for the computer and half for the boot
const placeLen = 16

// bornEnding ends the name of a lock file while the file is made and locked, before it moves into place. askEnding ends the name of
// the file through which one process asks another process to show its lock again, when the system cannot confirm that the other
// process runs
const (
	bornEnding = ".lock.new"
	askEnding  = ".ask"
)

// folder is the settings subfolder that has the process records
const folder = "processes"

// endedFolder keeps the records of processes that ended without closing them, until a process reads them
const endedFolder = "ended"

// orphansFile lists the long-lived programs that kept running after the icebath process that started them ended
const orphansFile = "orphans.json"

// lastFile keeps for each computer the record of the newest server that ended there, however it ended, so a later process knows how the
// server before it ended
const lastFile = "last_server.json"

// AsWindow, AsServer and AsCommand say what a process is: a terminal that runs the app, icebath server, or a command that runs once
const (
	AsWindow  = "window"
	AsServer  = "server"
	AsCommand = "command"
)

// Window identifies a window in a process and its current profile
type Window struct {
	ID      string `json:"id"`
	Profile string `json:"profile"`
}

// Child is a long-lived program started by an icebath process
type Child struct {
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	// Start is the program start time from the system, which separates the program from a later program with the same pid. Zero means
	// unknown
	Start int64 `json:"start_ticks,omitempty"`
	// Boot identifies the boot during which the program started. It is empty when the system has no boot id
	Boot    string `json:"boot,omitempty"`
	Purpose string `json:"purpose"`
	Profile string `json:"profile"`
	// Argv has the first words from the program command line
	Argv string `json:"argv,omitempty"`
	// Spawner is the key for the process that started the program
	Spawner string `json:"spawner,omitempty"`
}

// Process is the record for one icebath process
type Process struct {
	// Key comes from NewKey and is also the key for the process presence record
	Key     string    `json:"key"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	// Boot identifies the current boot on the computer that runs the process. It is empty when the system has no boot id
	Boot    string `json:"boot,omitempty"`
	Host    string `json:"host"`
	Purpose string `json:"purpose"`
	// Install, Program and Version identify the program install, the program file and its version
	Install string `json:"install"`
	Program string `json:"program"`
	Version string `json:"version,omitempty"`
	// Start is the starting profile for the process
	Start string `json:"start_profile,omitempty"`
	// Spawner is the key for the icebath process that started this process. It is empty when no icebath process started it
	Spawner  string   `json:"spawner,omitempty"`
	Windows  []Window `json:"windows"`
	Children []Child  `json:"children"`
	// Acked is the number for the last act in the settings folder journal that made this process stop its work on a profile
	Acked int64 `json:"acked,omitempty"`
	// Found is when another process found that this process ended without closing its record. It is zero while the process runs
	Found time.Time `json:"found,omitzero"`
	// ExitCode and ExitReason give the exit code and reason recorded by the process right before it ended itself, such as 75 and
	// startup_watchdog when the startup watchdog ended a server start that stalled. A process that ends without recording an exit leaves
	// them zero and empty
	ExitCode   int    `json:"exit_code,omitempty"`
	ExitReason string `json:"exit_reason,omitempty"`
	// Exited is when the process recorded its exit. It is zero while the process runs
	Exited time.Time `json:"exited,omitzero"`
	// Pressure is the host memory pressure at the last sample of the process, as monitoring.Pressure names it, empty before its first.
	// OOMGroup and OOMHost count the processes the kernel had killed for lack of memory at that sample, in the control group Cgroup tells
	// apart and on the whole computer, -1 where they could not be read (proc.OOMKills, proc.OOMGroup)
	Pressure string `json:"pressure,omitempty"`
	OOMGroup int64  `json:"oom_group,omitempty"`
	OOMHost  int64  `json:"oom_host,omitempty"`
	Cgroup   uint64 `json:"cgroup,omitempty"`
	// Sampled is when the process took that sample, which it takes every half minute while it runs: the last time it was known alive
	Sampled time.Time `json:"sampled,omitzero"`
}

// SameBoot reports whether the process of the record ran during the current boot of this computer, which the system names
func (p Process) SameBoot() bool {
	return p.Boot != "" && p.Boot == bootID()
}

// Recorded reports whether the process recorded its exit right before it ended itself (Self.Exiting)
func (p Process) Recorded() bool {
	return p.ExitReason != "" || !p.Exited.IsZero()
}

// Profiles lists each profile in use by a window in the process, once
func (p Process) Profiles() []string {
	var out []string
	for _, w := range p.Windows {
		if w.Profile != "" && !slices.Contains(out, w.Profile) {
			out = append(out, w.Profile)
		}
	}
	return out
}

// Self is the record for this process. The process holds the record lock until Close
type Self struct {
	dir     string
	mu      sync.Mutex
	process Process
	// lock is the lock file handle held by this process. held is the file info from when the process locked the file, which separates
	// the file from a file that someone put under the same name by hand
	lock *os.File
	held os.FileInfo
	// counted reports whether the file system counted a name for the lock file when the process locked it (fsx.Linked). A file system
	// that never counts names cannot prove that a file lost its name
	counted bool
	closed  bool
	// kept records what this process owns beyond its windows and started programs, such as a session or a profile act, by its key.
	// Another process takes over such a thing once this process counts as ended. looks ends the checks on the lock file, and it is nil
	// while the process owns nothing that needs them
	kept  map[string]bool
	looks chan struct{}
}

// known keeps what this process learned about keys. own has the keys for this process's records, which are always live. dead has keys
// found dead, which stay dead. lapsed has keys with a free lock for lockWait and no system answer, which count as dead until their lock
// is found held again. unheld maps each key with a watched lock to the number for its current watch, and watches counts the watches
// started so far
var known struct {
	sync.Mutex
	own     map[string]bool
	dead    map[string]bool
	lapsed  map[string]bool
	unheld  map[string]int
	watches int
}

// here keeps the place where this process runs, worked out once, and whether the system identifies the computer, which separates it from
// another computer with the same name
var here struct {
	once    sync.Once
	place   string
	machine bool
}

// place returns where this process runs, in the key format, with two halves. The first half identifies the computer by its host name,
// its system machine id and its pid space. The second half identifies the current boot. A pid identifies one process only among the
// processes in one place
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

// local reports whether the place in a key is this computer, in this boot or an earlier boot
func local(where string) bool {
	return len(where) == placeLen && computer(where) == computer(place())
}

// NewKey returns a new key for this process: its pid, the current time in nanoseconds, eight random hex digits, the process start time
// from the system (zero when the system has no start time) and the place where the process runs. No two live processes share a pid at
// one moment, and a later process with the same pid starts at a later moment, so a key found dead never identifies a live process. The
// pid, the start time and the place let another process in the same place ask the system whether this process still runs
func NewKey() string {
	var suffix [4]byte
	rand.Read(suffix[:])
	start, ok := proc.StartTime(os.Getpid())
	// Ticks counted from a boot without an id cannot identify a process
	if !ok || start < 0 || (runtime.GOOS == "linux" || runtime.GOOS == "android") && bootID() == "" {
		start = 0
	}
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + hex.EncodeToString(suffix[:]) + "-" +
		strconv.FormatInt(start, 36) + "-" + place()
}

// named returns the pid, start time and place in a key. The start time is zero when the system did not report a start time. A key that
// NewKey did not make returns false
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

// shaped reports whether the text can be a record key, which must also be a valid file name
func shaped(key string) bool {
	return key != "" && !strings.ContainsAny(key, `/\.`) && len(key) <= 64
}

// listed reports whether a name in the records folder, without its ending, is the key of a record rather than of the orphans list or of
// the servers that ended
func listed(key string) bool {
	return shaped(key) && key != strings.TrimSuffix(orphansFile, ".json") && key != strings.TrimSuffix(lastFile, ".json")
}

// computer returns the half of the place in a key that identifies the computer
func computer(where string) string {
	return where[:placeLen/2]
}

// bootID returns the current boot id for this computer, or an empty string when the system has no boot id
func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return bootSession()
	}
	return strings.TrimSpace(string(data))
}

// Join writes this process's record and holds its lock until Close. It fills in an empty key, pid, start, boot and host. A process that
// cannot write its record must not own sessions
func Join(dir string, p Process) (*Self, error) {
	p.Key = cmp.Or(p.Key, NewKey())
	// The key identifies its process, so another process can ask the system about that process when the lock file is gone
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
	// The folder is private like the other folders in the settings folder. The settings folder mode decides who may use it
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

// locked makes the lock file at path, which must not exist yet, and takes its lock. It returns the open file and its file info. Another
// process tests the lock for a moment when it asks whether this process runs, so locked tries a held lock again up to again times, a
// moment apart. It never opens an existing file at the path (fsx.NewLocked)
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
			// Every process with access to the folder opens the lock file to test it, regardless of the umask that created it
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

// write writes the record in its current state. Other processes read it, so it is not private
func (s *Self) write(p Process) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(recordPath(s.dir, p.Key), append(data, '\n'), 0o644)
}

// Key returns the key for this process's record
func (s *Self) Key() string {
	if s == nil {
		return ""
	}
	return s.process.Key
}

// Dir returns the settings folder that has the record
func (s *Self) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Process returns the current record for this process
func (s *Self) Process() Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.process)
}

// Update applies change to this process's record and writes the record again. The key, pid and start stay unchanged regardless of what
// change does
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
	// The first window or program starts the checks on the lock file, and removing the last window or program ends them
	s.guard()
	return nil
}

// Exiting writes the exit code and reason into this process's record right before the process ends itself, so the process that later
// finds the record knows why this process ended. The process ends anyway, so a write that fails leaves the record unchanged without an
// error
func (s *Self) Exiting(code int, reason string) {
	s.Update(func(p *Process) { p.ExitCode, p.ExitReason, p.Exited = code, reason, time.Now() })
}

// Keep records whether this process has the named thing, which another process takes over once this process counts as ended, such
// as a session it owns or an active profile act. While the process has any such thing, a window or a program it started, it checks its
// lock file every lockMend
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

// guard starts the checks on the lock file when this process has something to keep and no checks run, and ends them when it has
// nothing to keep. The caller holds the record mutex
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

// look checks the lock file through its path right away and again until done closes, and restores anything that is missing. It checks
// again when the system reports that the lock, record or ask file for this process was made, replaced or removed. That watch is an
// fsx.NewNameWatch, which never opens those files. look also checks every lockMend unless the watch is trusted (fsx.Watch.Trusted). That
// covers a share where another computer writes, a folder that could not be watched, and a system where the watch has not passed its proof
// in this process. Other processes rely on a check within lockMend
func (s *Self) look(done chan struct{}) {
	key := s.process.Key
	watch := fsx.NewNameWatch(lockPath(s.dir, key), recordPath(s.dir, key), askPath(s.dir, key))
	defer watch.Close()
	for {
		s.mu.Lock()
		// The checks may have ended while this check waited for the mutex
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

// Mend restores the lock file or the record when someone deleted either file while the process runs, so other processes still find the
// process live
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

// placed reports whether the lock file path leads to the file held by this process, and whether the check could decide. It compares the
// file at the path with the file info from when the process locked it. It never opens the lock file a second time, because closing a
// second handle on some network file systems releases the lock on the first handle. When sure is set, it opens the folder first, because
// a file system that caches a folder refreshes the folder on open and then answers the name lookup from fresh data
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

// opens reports whether a file exists at the path by opening it, and whether the open could decide. A file system asks its server when
// a file opens, regardless of the name data it cached
func opens(path string) (there, told bool) {
	f, err := os.Open(path)
	if err == nil {
		f.Close()
		return true, true
	}
	return false, errors.Is(err, fs.ErrNotExist)
}

// mend is Mend for a caller that holds the record mutex. When sure is set, the checks bypass the folder data that a file system caches,
// and mend answers a process in another place that asked this process to show its lock again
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
		// The process asks the file itself whether it still has a name through the handle on its lock. That check bypasses any name data
		// a file system caches
		unlinked = s.lock != nil && s.counted && !fsx.Linked(s.lock)
	}
	// The process puts the lock file in place again when its name is gone or leads to another file. Its knowledge about the name may be
	// older than the name itself, so it also does that when the file has no name left, when its record is gone, or when a process in
	// another place does not see the lock held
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

// remake puts a new lock file held by this process at the path. It makes and locks the file under another name and then moves it over,
// so the path never leads to a free lock. It releases the previously held file afterwards, because the path no longer leads to it
func (s *Self) remake(path string) {
	// A deleted folder is made private again, the same way Join makes it
	os.MkdirAll(filepath.Dir(path), 0o700)
	born := bornPath(s.dir, s.process.Key)
	os.Remove(born)
	lock, held, err := locked(born, 0)
	if err != nil {
		// When no file can be made now, the process keeps its current lock
		return
	}
	if os.Rename(born, path) != nil {
		// On systems like Windows, a file with an open handle cannot move. The process then clears the path and makes the file there. It
		// releases the previously held file first, because a share may keep the name for a deleted file while a handle holds the file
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

// unbury reverses the reap by a process that wrongly found this process ended. It removes this process's record from the ended records
// and from the servers that ended, and its programs from the orphans list
func (s *Self) unbury() {
	os.Remove(filepath.Join(s.dir, folder, endedFolder, s.process.Key+".json"))
	if last := filepath.Join(s.dir, folder, lastFile); fsx.Exists(last) {
		fsx.UpdateJSON(last, 0o644, func(kept *map[string]Process) error {
			maps.DeleteFunc(*kept, func(_ string, p Process) bool { return p.Key == s.process.Key })
			return nil
		})
	}
	if mine := s.process.Children; len(mine) > 0 {
		PruneOrphans(s.dir, func(c Child) bool {
			return !slices.ContainsFunc(mine, func(m Child) bool { return m.PID == c.PID && m.Start == c.Start })
		})
	}
}

// Close removes the record, releases its lock and moves the children that still run to the orphans list. A record that holds the exit
// the process recorded moves to the ended records instead, so the next process reports why it ended, and a server's record stays as the
// newest server that ended (LastServer). A second Close does nothing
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
	keepLast(s.dir, s.process)
	if s.process.Recorded() {
		err = errors.Join(err, bank(s.dir, s.process))
	}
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

// clone returns a copy of the record with its own lists, so a change to the copy leaves the original unchanged
func clone(p Process) Process {
	p.Windows = slices.Clone(p.Windows)
	p.Children = slices.Clone(p.Children)
	return p
}

// Live reports whether the process with the key still runs. It moves the record for a dead process to the ended records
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
		// A lock that cannot be tested cannot prove that its process is gone
		return true
	}
	if held {
		// The process holds the lock, so any watch on the key ends here, and a lapsed key is live again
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

// holds reports whether a process holds the key lock now. When sure is set, it opens the folder first, because a file system that caches
// a folder asks its server for changes when the folder opens, so it finds a lock file restored since the last check
func holds(dir, key string, sure bool) (bool, error) {
	if sure {
		if f, err := os.Open(filepath.Join(dir, folder)); err == nil {
			f.Close()
		}
	}
	return fsx.Locked(lockPath(dir, key))
}

// bury records the key as dead. A key with a dead process confirmed by the system (watch zero) stays dead for good. Any other key stays
// dead until its lock is found held again, because only the lock speaks for that process, and a watch above zero records the key only
// while that watch is still current on the key. bury reports whether it recorded the key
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

// ended reports whether the process with a key and a free lock has ended. A lock is free once its process ended, but also while someone
// deleted the lock file by hand, or while the file is made and not locked yet, so the lock is not enough proof. For a process in this
// place the system decides: the process ended when no process has its pid, or when the process with that pid started at another time. A
// process outside the system's view, such as a process on another computer, counts as running while a watcher checks its lock for
// lockWait, and await then settles it. A process from an earlier boot on this computer ended with that boot. A key that NewKey did not
// make belongs to no process. sure reports whether the system answered for the exact process, which is the only proof that makes the end
// final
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

// old reports whether another process may remove the files under the key without a report. A watch asks after it found the lock free at
// every check. The files qualify when the lock file exists, which a living process holds from the moment the file is in place, and
// neither the lock file nor the record changed for endedKept. A record without a lock file stays, because its process may still run after
// someone deleted the lock file by hand
func old(dir, key string) bool {
	lock, err := os.Lstat(lockPath(dir, key))
	if err != nil || time.Since(lock.ModTime()) < endedKept {
		return false
	}
	record, err := os.Lstat(recordPath(dir, key))
	return err != nil || time.Since(record.ModTime()) >= endedKept
}

// await tests the key lock for lockWait. It asks the process through a file to show its lock again. A living process that owns anything
// checks every lockMend, restores a lost lock file and answers the request, so a lock that stays free at every check belongs to a process
// that ended, or to a process that owns nothing and is live again once its lock is found held. The watch ends at once when this check or
// Live finds the lock held. Only a process on this computer counts as ended with its programs kept as orphans (reap). The files from a
// process on another computer belong to the processes on that computer, and await removes them without a report once they are old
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

// Find returns the record for the live process with the key
func Find(dir, key string) (Process, bool) {
	if !Live(dir, key) {
		return Process{}, false
	}
	p, ok := read(recordPath(dir, key))
	return p, ok
}

// Settled returns a stamp for the process records in the settings folder from one look at their folder. Every record is added,
// rewritten and removed in full at its place there, so the stamp changes when a process arrives, changes its record or leaves. A process
// that ends without removing its record changes nothing here, so a caller that waits on that process tests its lock. The second result
// reports whether the folder was settled at that moment (fsx.Settled). A caller retakes a look taken while the folder was not settled,
// because two records written within one folder clock tick can leave the stamp unchanged
func Settled(dir string) (string, bool) {
	return fsx.Settled(Folder(dir))
}

// Folder returns the folder that has the process records for the settings folder, which a watch on the records watches.
func Folder(dir string) string {
	return filepath.Join(dir, folder)
}

// Orphaned reports whether the settings folder lists long-lived programs that outlived the icebath process that started them, some of
// which may still run. It takes one look at the orphans file size, and a file with an empty list or null has no programs
func Orphaned(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, folder, orphansFile))
	return err == nil && info.Size() > int64(len("null\n"))
}

// List returns the live processes in the settings folder, the oldest process first. It moves the records for dead processes to the
// ended records
func List(dir string) []Process {
	entries, err := os.ReadDir(filepath.Join(dir, folder))
	if err != nil {
		return nil
	}
	var out []Process
	for _, entry := range entries {
		key, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() || !listed(key) {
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

// Keys returns the keys for the live processes in the settings folder, including a process with a record or lock file that someone
// deleted by hand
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
		if !ok || !listed(key) || slices.Contains(out, key) {
			continue
		}
		if Live(dir, key) {
			out = append(out, key)
		}
	}
	return out
}

// read returns the record at the path, and false when the file is missing or does not parse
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

// reap moves a dead process's record to the ended records, and to the servers that ended for a server, and its children to the orphans
// list, and removes its lock file
func reap(dir, key string) {
	path := recordPath(dir, key)
	p, ok := read(path)
	if ok {
		p.Found = time.Now()
		bank(dir, p)
		keepLast(dir, p)
		adopt(dir, p.Children)
	}
	os.Remove(path)
	os.Remove(lockPath(dir, key))
	os.Remove(bornPath(dir, key))
	os.Remove(askPath(dir, key))
}

// bank writes a record into the ended records, where Ended finds it
func bank(dir string, p Process) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(dir, folder, endedFolder, p.Key+".json"), append(data, '\n'), 0o644)
}

// keepLast keeps the record of a server that ended as the newest server that ended on its computer, unless one that started later ended
// there already
func keepLast(dir string, p Process) {
	_, _, where, ok := named(p.Key)
	if !ok || p.Purpose != AsServer {
		return
	}
	p.Windows, p.Children = nil, nil
	fsx.UpdateJSON(filepath.Join(dir, folder, lastFile), 0o644, func(kept *map[string]Process) error {
		if *kept == nil {
			*kept = map[string]Process{}
		}
		if was, has := (*kept)[computer(where)]; !has || !was.Started.After(p.Started) {
			(*kept)[computer(where)] = p
		}
		return nil
	})
}

// LastServer returns the record of the newest server on this computer that ended with the settings folder, closed or found ended. Its
// Found is zero when it closed its record, and it holds the exit it recorded right before it ended itself, if it did
func LastServer(dir string) (Process, bool) {
	kept, _ := fsx.ReadJSON[map[string]Process](filepath.Join(dir, folder, lastFile))
	p, ok := kept[computer(place())]
	return p, ok && p.Key != ""
}

// Ended returns the processes that ended without closing their record, and those that recorded their exit before they closed it. It
// returns each process to one caller once and then removes it
func Ended(dir string) []Process {
	ended := filepath.Join(dir, folder, endedFolder)
	// List moves the records for gone processes here when it finds them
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
		// Only the caller that removes the record reports it
		if os.Remove(path) != nil || !ok {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.Started.Compare(b.Started) })
	return out
}

// adopt adds the children to the orphans list in the settings folder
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

// Orphans returns the long-lived programs that outlived their icebath process, from the last saved list. Some of them may have ended
// since
func Orphans(dir string) []Child {
	kept, _ := fsx.ReadJSON[[]Child](filepath.Join(dir, folder, orphansFile))
	return kept
}

// PruneOrphans keeps only the orphans that keep reports as still running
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
