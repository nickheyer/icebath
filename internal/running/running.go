// Package running tracks active icebath processes, their windows, and spawned child processes under a shared config directory. Each
// process locks its record file for its lifetime; if a lock is free, liveness is confirmed via the OS or by waiting lockWait to rule out
// manual lock deletion or concurrent creation.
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

// lockMend is the max interval between self-lock checks while this process owns resources (windows, children, or kept items). When the
// file watch is trusted, checks run immediately on file changes instead.
const lockMend = 2 * time.Second

// lockWait is how long a lock must stay free before treating an unverifiable remote process as dead (3x lockMend).
const lockWait = 3 * lockMend

// lockLook is the polling interval when watching a free lock during lockWait.
const lockLook = 250 * time.Millisecond

// endedKept is how long records and lock files from remote exited processes are retained before cleanup.
const endedKept = 30 * 24 * time.Hour

// placeLen is the hex length of the host+boot identifier in process keys.
const placeLen = 16

// Temporary lock creation and cross-process probe file suffixes.
const (
	bornEnding = ".lock.new"
	askEnding  = ".ask"
)

// folder is the directory under config root storing process records.
const folder = "processes"

// endedFolder stores records of processes that exited uncleanly or logged an exit reason until read by Ended.
const endedFolder = "ended"

// orphansFile tracks long-lived child processes that outlived their parent icebath process.
const orphansFile = "orphans.json"

// lastFile stores the most recent exited server record per host.
const lastFile = "last_server.json"

// Process purpose constants.
const (
	AsWindow  = "window"
	AsServer  = "server"
	AsCommand = "command"
)

// Window identifies a UI window and its active profile.
type Window struct {
	ID      string `json:"id"`
	Profile string `json:"profile"`
}

// Child describes a long-lived subprocess spawned by an icebath process.
type Child struct {
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	// Start is the OS process start ticks used to detect PID reuse, or zero if unavailable.
	Start int64 `json:"start_ticks,omitempty"`
	// Boot is the OS boot ID when the process started, or empty if unavailable.
	Boot    string `json:"boot,omitempty"`
	Purpose string `json:"purpose"`
	Profile string `json:"profile"`
	// Argv contains the initial command-line arguments.
	Argv string `json:"argv,omitempty"`
	// Spawner is the parent process record key.
	Spawner string `json:"spawner,omitempty"`
}

// Process represents a running or recently exited icebath process.
type Process struct {
	Key     string    `json:"key"`
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	// Boot is the OS boot ID, or empty if unavailable.
	Boot    string `json:"boot,omitempty"`
	Host    string `json:"host"`
	Purpose string `json:"purpose"`
	// Install, Program, and Version identify the executable installation.
	Install string `json:"install"`
	Program string `json:"program"`
	Version string `json:"version,omitempty"`
	// Start is the initial profile for the process.
	Start string `json:"start_profile,omitempty"`
	// Spawner is the parent icebath process key, if any.
	Spawner  string   `json:"spawner,omitempty"`
	Windows  []Window `json:"windows"`
	Children []Child  `json:"children"`
	// Acked is the highest profile journal sequence number acknowledged by this process.
	Acked int64 `json:"acked,omitempty"`
	// Found is when another process reaped this process after an unclean exit, or zero while running.
	Found time.Time `json:"found,omitzero"`
	// ExitCode, ExitReason, and Exited record self-reported exit details (for example, 75 / startup_watchdog).
	ExitCode   int       `json:"exit_code,omitempty"`
	ExitReason string    `json:"exit_reason,omitempty"`
	Exited     time.Time `json:"exited,omitzero"`
	// Pressure, OOMGroup, OOMHost, and Cgroup store the latest memory pressure and OOM kill counts (-1 if unreadable).
	Pressure string `json:"pressure,omitempty"`
	OOMGroup int64  `json:"oom_group,omitempty"`
	OOMHost  int64  `json:"oom_host,omitempty"`
	Cgroup   uint64 `json:"cgroup,omitempty"`
	// Resident, Total, Available, and Swap store the last sampled own resident memory, host total and available memory, and swap in
	// use, in bytes (0 when unread), so the next start can show them as evidence for an unclean exit.
	Resident  int64 `json:"resident,omitempty"`
	Total     int64 `json:"mem_total,omitempty"`
	Available int64 `json:"mem_available,omitempty"`
	Swap      int64 `json:"swap_used,omitempty"`
	// Sampled is the timestamp of the last memory/liveness heartbeat.
	Sampled time.Time `json:"sampled,omitzero"`
}

// SameBoot reports whether the record originated during the current OS boot.
func (p Process) SameBoot() bool {
	return p.Boot != "" && p.Boot == bootID()
}

// Recorded reports whether the process logged its own exit via Self.Exiting.
func (p Process) Recorded() bool {
	return p.ExitReason != "" || !p.Exited.IsZero()
}

// Profiles returns the unique profile names open across p.Windows.
func (p Process) Profiles() []string {
	var out []string
	for _, w := range p.Windows {
		if w.Profile != "" && !slices.Contains(out, w.Profile) {
			out = append(out, w.Profile)
		}
	}
	return out
}

// Self manages the live process record and lock file for the current process until Close.
type Self struct {
	dir     string
	mu      sync.Mutex
	process Process
	// lock is the open lock file handle, and held is its FileInfo to detect external replacement.
	lock *os.File
	held os.FileInfo
	// counted reports whether the filesystem tracks link counts on lock (fsx.Linked).
	counted bool
	closed  bool
	// kept tracks external resources owned by this process; looks stops the self-lock monitor when empty.
	kept  map[string]bool
	looks chan struct{}
}

// known caches process key liveness and active lock-watch state.
var known struct {
	sync.Mutex
	own     map[string]bool
	dead    map[string]bool
	lapsed  map[string]bool
	unheld  map[string]int
	watches int
}

// here caches the host+boot place identifier for this process.
var here struct {
	once    sync.Once
	place   string
	machine bool
}

// place returns the 16-hex-char host and boot identifier used in process keys.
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

// local reports whether where belongs to this machine (current or earlier boot).
func local(where string) bool {
	return len(where) == placeLen && computer(where) == computer(place())
}

// NewKey builds a unique process record key encoding PID, timestamp, random suffix, OS start ticks, and host/boot place.
func NewKey() string {
	var suffix [4]byte
	rand.Read(suffix[:])
	start, ok := proc.StartTime(os.Getpid())
	// Reject start ticks on Linux/Android when boot_id is unavailable because ticks are relative to boot.
	if !ok || start < 0 || (runtime.GOOS == "linux" || runtime.GOOS == "android") && bootID() == "" {
		start = 0
	}
	return strconv.Itoa(os.Getpid()) + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + hex.EncodeToString(suffix[:]) + "-" +
		strconv.FormatInt(start, 36) + "-" + place()
}

// named parses PID, start ticks, and place from a key created by NewKey.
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

// shaped reports whether key is a valid record file stem.
func shaped(key string) bool {
	return key != "" && !strings.ContainsAny(key, `/\.`) && len(key) <= 64
}

// listed reports whether a stem in the processes directory is a process key rather than orphansFile or lastFile.
func listed(key string) bool {
	return shaped(key) && key != strings.TrimSuffix(orphansFile, ".json") && key != strings.TrimSuffix(lastFile, ".json")
}

// computer returns the machine portion of a place string.
func computer(where string) string {
	return where[:placeLen/2]
}

// bootID returns the current OS boot ID, or empty if unavailable.
func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return bootSession()
	}
	return strings.TrimSpace(string(data))
}

// Join acquires the process lock and writes this process's record in dir, populating missing key, PID, start time, boot ID, and host.
func Join(dir string, p Process) (*Self, error) {
	p.Key = cmp.Or(p.Key, NewKey())
	// Validate key format so peers can query OS liveness if the lock file is removed.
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
	// Keep the processes directory private like other config directories.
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

// locked creates and locks path exclusively (via fsx.NewLocked), retrying up to again times if a peer is probing the lock.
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
			// Ensure peer processes with directory access can open the lock file to test it regardless of umask.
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

// write persists the process record with world-readable mode so peers can inspect it.
func (s *Self) write(p Process) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(recordPath(s.dir, p.Key), append(data, '\n'), 0o644)
}

// Key returns the process record key.
func (s *Self) Key() string {
	if s == nil {
		return ""
	}
	return s.process.Key
}

// Dir returns the config directory containing this process record.
func (s *Self) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Process returns a snapshot of the current process record.
func (s *Self) Process() Process {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clone(s.process)
}

// Update mutates the process record via change and writes it to disk, preserving Key, PID, and Started.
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
	// Start or stop the self-lock monitor based on whether windows or children remain.
	s.guard()
	return nil
}

// Exiting records exit code and reason before process termination so subsequent processes can inspect why it exited.
func (s *Self) Exiting(code int, reason string) {
	s.Update(func(p *Process) { p.ExitCode, p.ExitReason, p.Exited = code, reason, time.Now() })
}

// Keep marks whether this process owns a named resource (such as a session or profile operation), enabling periodic lock monitoring while
// non-empty.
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

// guard starts or stops the self-lock monitor goroutine as needed. Caller must hold s.mu.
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

// look monitors the lock, record, and probe files via fsx.NewNameWatch (plus lockMend polling until trusted) and restores deleted files.
func (s *Self) look(done chan struct{}) {
	key := s.process.Key
	watch := fsx.NewNameWatch(lockPath(s.dir, key), recordPath(s.dir, key), askPath(s.dir, key))
	defer watch.Close()
	for {
		s.mu.Lock()
		// Guard against guard() stopping this monitor while waiting for s.mu.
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

// Mend restores the lock or record file if deleted externally while the process is running.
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

// placed reports whether path points to this process's held lock file without opening a second handle (which would drop locks on some
// network filesystems). When sure is true, it opens the parent directory first to bypass cached directory entries.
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

// opens probes whether path exists by opening it directly, bypassing cached directory metadata.
func opens(path string) (there, told bool) {
	f, err := os.Open(path)
	if err == nil {
		f.Close()
		return true, true
	}
	return false, errors.Is(err, fs.ErrNotExist)
}

// mend repairs missing or replaced lock and record files. When sure is true, checks bypass filesystem caches and respond to peer probes.
// Caller must hold s.mu.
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
		// Check link count on the open handle to detect unlinking behind cached directory entries.
		unlinked = s.lock != nil && s.counted && !fsx.Linked(s.lock)
	}
	// Recreate the lock file if missing, replaced, unlinked, missing record, or requested by a peer probe.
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

// remake atomically replaces the lock file with a newly locked file, falling back to remove-and-recreate where open handles cannot rename.
func (s *Self) remake(path string) {
	// Recreate the processes directory with private permissions if deleted.
	os.MkdirAll(filepath.Dir(path), 0o700)
	born := bornPath(s.dir, s.process.Key)
	os.Remove(born)
	lock, held, err := locked(born, 0)
	if err != nil {
		// Retain the existing lock handle if creating a new one fails.
		return
	}
	if os.Rename(born, path) != nil {
		// On Windows and some network shares, open handles block rename; release the old handle before recreating at path.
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

// unbury reverses a premature reap by removing this process from ended records, last_server.json, and orphans.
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

// Close removes the process record and lock, moves remaining children to orphans, and archives recorded exits for Ended/LastServer.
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

// clone returns a shallow copy of p with cloned Windows and Children slices.
func clone(p Process) Process {
	p.Windows = slices.Clone(p.Windows)
	p.Children = slices.Clone(p.Children)
	return p
}

// Live reports whether the process identified by key is still running, reaping dead processes into the ended folder.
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
		// Treat an untestable lock as live rather than falsely reaping.
		return true
	}
	if held {
		// Lock is active; cancel any pending watch and clear lapsed state.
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

// holds reports whether key's lock is currently held, opening the directory first when sure is true to bypass folder caching.
func holds(dir, key string, sure bool) (bool, error) {
	if sure {
		if f, err := os.Open(filepath.Join(dir, folder)); err == nil {
			f.Close()
		}
	}
	return fsx.Locked(lockPath(dir, key))
}

// bury marks key as permanently dead (watch == 0) or lapsed until its lock reappears, returning whether the update applied.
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

// ended checks OS process liveness for local keys or starts an async lockWait watch for remote/unverifiable keys. sure indicates OS proof.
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

// old reports whether an unheld lock and its record have aged past endedKept and can be cleaned up without reporting.
func old(dir, key string) bool {
	lock, err := os.Lstat(lockPath(dir, key))
	if err != nil || time.Since(lock.ModTime()) < endedKept {
		return false
	}
	record, err := os.Lstat(recordPath(dir, key))
	return err != nil || time.Since(record.ModTime()) >= endedKept
}

// await probes key via askPath and polls its lock for lockWait; if still free, marks it lapsed and archives local processes or cleans up old
// remote files.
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

// Find returns the process record for key if it is currently live.
func Find(dir, key string) (Process, bool) {
	if !Live(dir, key) {
		return Process{}, false
	}
	p, ok := read(recordPath(dir, key))
	return p, ok
}

// Settled returns a directory change token and settled flag for the processes folder via fsx.Settled.
func Settled(dir string) (string, bool) {
	return fsx.Settled(Folder(dir))
}

// Folder returns the processes directory path under dir.
func Folder(dir string) string {
	return filepath.Join(dir, folder)
}

// Orphaned reports whether orphans.json exists and contains a non-empty list.
func Orphaned(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, folder, orphansFile))
	return err == nil && info.Size() > int64(len("null\n"))
}

// List returns all live processes in dir sorted by start time, reaping any dead ones found.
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

// Keys returns the keys of all live processes in dir, including processes missing either their record or lock file.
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

// read loads and parses a Process record from path, returning false if missing or invalid.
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

// reap archives a dead process's record to ended, updates last_server.json, adopts its children as orphans, and deletes live files.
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

// bank writes p into the ended directory for consumption by Ended.
func bank(dir string, p Process) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(filepath.Join(dir, folder, endedFolder, p.Key+".json"), append(data, '\n'), 0o644)
}

// keepLast updates last_server.json if p is a server started at least as recently as the stored entry for this host.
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

// LastServer returns the most recently started exited server record for this host, if any.
func LastServer(dir string) (Process, bool) {
	kept, _ := fsx.ReadJSON[map[string]Process](filepath.Join(dir, folder, lastFile))
	p, ok := kept[computer(place())]
	return p, ok && p.Key != ""
}

// Ended consumes and returns records of processes that crashed or exited with a recorded reason, sorted by start time.
func Ended(dir string) []Process {
	ended := filepath.Join(dir, folder, endedFolder)
	// Trigger reaping of any dead processes before reading ended records.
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
		// Only the caller that successfully removes the file reports it.
		if os.Remove(path) != nil || !ok {
			continue
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Process) int { return a.Started.Compare(b.Started) })
	return out
}

// adopt appends children to orphans.json, deduplicating by PID and Start.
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

// Orphans returns the persisted list of child processes that outlived their parent icebath process.
func Orphans(dir string) []Child {
	kept, _ := fsx.ReadJSON[[]Child](filepath.Join(dir, folder, orphansFile))
	return kept
}

// PruneOrphans filters orphans.json to keep only entries where keep returns true.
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
