package fsx

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// lockPoll is the pause between attempts at a lock file that another holder has
const lockPoll = 50 * time.Millisecond

// breakWait is the shortest wait for the fresh lock file after this process broke a dead holder's lock. Only live processes contend for
// the fresh file, so a short wait is enough even when the caller's timeout passed already
const breakWait = 5 * time.Second

// breakEnding ends the name for the file that a process locks while it breaks a dead holder's lock, so two processes never break one
// lock together
const breakEnding = ".break"

// recordMax is the size limit for the holder record read from a lock file
const recordMax = 4096

// TryLock takes the advisory lock on the lock file at path without waiting. The file and its folder are made when missing, and the file
// is never opened through a link. TryLock returns the release, or false while another process or handle holds the lock. TryLock never
// removes the file, so a process waiting on it never holds a lock on a file gone from its folder
func TryLock(path string) (release func(), ok bool, err error) {
	f, err := openLock(path)
	if err != nil {
		return nil, false, err
	}
	if ok, err = tryLock(f); err != nil || !ok {
		f.Close()
		return nil, false, err
	}
	return hold(f), true, nil
}

// Lock takes the advisory lock on the lock file at path, made with its folder when missing. Lock waits while another process or handle
// holds the lock until ctx is done or the timeout passes. A zero timeout tries once, and a negative one waits for as long as it takes
func Lock(ctx context.Context, path string, timeout time.Duration) (release func(), err error) {
	f, err := openLock(path)
	if err != nil {
		return nil, err
	}
	var expired <-chan time.Time
	if timeout >= 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	var poll *time.Ticker
	for {
		ok, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if ok {
			return hold(f), nil
		}
		if poll == nil {
			poll = time.NewTicker(lockPoll)
			defer poll.Stop()
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-expired:
			f.Close()
			return nil, &TimeoutError{Path: path, Timeout: timeout, Holder: holder(path)}
		}
	}
}

// Record is the holder record that a recorded lock file keeps: the process, the namespace where its pid is unique, its start time and
// the moment it took the lock. The holder writes the record under the lock and clears it before a normal release, so a record in a
// contended file means that its holder ended without a release
type Record struct {
	// At is the moment the holder took the lock, in seconds since 1970
	At float64 `json:"acquired_at"`
	// PID is the holder's process id
	PID int `json:"pid"`
	// Namespace identifies where the pid is unique: the pid namespace and the boot on Linux, the boot on macOS, the computer on Windows
	// and the host name on other systems. It is empty when the holder could not read it
	Namespace string `json:"pidns,omitempty"`
	// Ticks is the holder's start time in system units. It is nil when the system does not report a start time
	Ticks *int64 `json:"start_ticks"`
}

// LockRecorded takes the advisory lock on the lock file at path the way Lock does, and keeps a Record for this process in the file while
// it holds the lock. A zero timeout tries once, and a negative one waits until ctx is done. When Dead finds the recorded holder ended
// while the lock stays held, which happens when a child inherited the holder's descriptor, the file moves away and the lock is taken on
// a fresh file. LockRecorded returns the release, which clears the record before it unlocks. Otherwise it returns false and the record
// that the holder wrote, nil when that holder recorded nothing. An error reports a failure that waiting cannot fix
func LockRecorded(ctx context.Context, path string, timeout time.Duration) (release func(), held bool, holder *Record, err error) {
	f, err := openRecord(path)
	if err != nil {
		return nil, false, nil, err
	}
	bounded := timeout >= 0
	deadline := time.Now().Add(max(timeout, 0))
	var (
		// Dead holder records from earlier attempts, which decide when the lock is broken
		seen suspicion
		// Whether a dead holder found by the deadline still gets one more poll for the second read
		grace = true
		// Whether the last attempt opened the file again, which the next attempt tries at once
		fresh bool
		poll  *time.Ticker
	)
	for {
		ok, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, false, holder, err
		}
		switch {
		case !sameFile(f, path):
			// Another process moved the file away or removed it, so a lock on this file keeps nobody out
			if ok {
				_ = unlock(f)
			}
			f.Close()
			if f, err = openRecord(path); err != nil {
				return nil, false, holder, err
			}
			seen.raw = ""
			if !fresh {
				fresh = true
				continue
			}
		case ok:
			return holdRecorded(f), true, nil, nil
		default:
			record, raw := recorded(f)
			holder = record
			if !seen.weigh(record, raw) {
				break
			}
			freed, err := breakLock(f, path, raw)
			if err != nil {
				f.Close()
				return nil, false, holder, err
			}
			if freed {
				seen.broke = true
				f.Close()
				if f, err = openRecord(path); err != nil {
					return nil, false, holder, err
				}
				deadline = later(deadline, time.Now().Add(breakWait))
				fresh = true
				continue
			}
		}
		fresh = false
		if bounded && !time.Now().Before(deadline) {
			if seen.raw == "" || !grace {
				f.Close()
				return nil, false, holder, nil
			}
			grace = false
		}
		if poll == nil {
			poll = time.NewTicker(lockPoll)
			defer poll.Stop()
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			f.Close()
			return nil, false, holder, ctx.Err()
		}
	}
}

// suspicion keeps the dead holder record that a wait read at its last attempt. A lock is broken only after the same dead record is read
// twice one poll apart: a holder that took the lock and has not written its record yet has written it by then, so its lock is never
// broken. One wait breaks a lock once at most
type suspicion struct {
	// raw is the dead record from the last attempt, empty when that attempt did not read a dead record
	raw string
	// broke is true once the wait broke a lock
	broke bool
}

// weigh takes the record that one attempt read, with its raw text, and reports whether the lock is due to be broken now
func (s *suspicion) weigh(record *Record, raw string) bool {
	switch {
	case s.broke || !Dead(record):
		s.raw = ""
	case raw != s.raw:
		s.raw = raw
	default:
		s.raw = ""
		return true
	}
	return false
}

// later returns the later of two moments
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Dead reports whether the holder in a record has ended for certain: no process has its pid, the process with the pid is a zombie on
// Linux, or the process with the pid started at another time than the record says. Every case the system cannot settle gives false, so a live
// holder never loses its lock. These cases are a missing record, a pid out of range, a pid from another namespace, a process that this
// process may not inspect, and a record or a system without a start time
func Dead(r *Record) bool {
	if r == nil || r.PID <= 0 || r.PID > math.MaxInt32 || !checkable(r.Namespace) {
		return false
	}
	ended, start, known := lifeOf(r.PID)
	switch {
	case ended:
		return true
	case r.Ticks == nil || !known:
		return false
	}
	return start != *r.Ticks
}

// checkable reports whether a pid recorded in the namespace may be looked up here. A system without namespaces looks up every pid, and
// so does a record without a namespace, because its holder could not read one either. A record from another namespace is never looked
// up, and neither is a record with a namespace while this process cannot read its own
func checkable(stamp string) bool {
	local, has := namespace()
	switch {
	case !has, stamp == "":
		return true
	case local == "":
		return false
	}
	return stamp == local
}

// String describes the holder for a log line: the process and how long ago it took the lock
func (r *Record) String() string {
	if r == nil {
		return "an unknown process that recorded nothing"
	}
	text := "process " + strconv.Itoa(r.PID)
	if r.At <= 0 || r.At >= math.MaxInt64/1e9 {
		return text
	}
	if age := time.Since(time.Unix(0, int64(r.At*1e9))); age >= 0 {
		text += ", which took the lock " + strs.Rounded(age) + " ago"
	}
	return text
}

// holdRecorded writes this process's Record into the locked file and returns the release
func holdRecorded(f *os.File) func() {
	pid := os.Getpid()
	r := Record{At: float64(time.Now().UnixNano()) / 1e9, PID: pid}
	r.Namespace, _ = namespace()
	if _, start, known := lifeOf(pid); known {
		r.Ticks = &start
	}
	data, _ := json.Marshal(r)
	return stamped(f, string(data))
}

// recorded reads the holder record in the lock file f past the pad byte, and returns the raw text along with the record. The record is
// nil when the file has no record that gives a pid
func recorded(f *os.File) (*Record, string) {
	buf := make([]byte, recordMax)
	n, _ := f.ReadAt(buf, 1)
	raw := bytes.TrimSpace(buf[:n])
	var r Record
	if json.Unmarshal(raw, &r) != nil || r.PID <= 0 {
		return nil, string(raw)
	}
	return &r, string(raw)
}

// sameFile reports whether the path still points to the file that f has open, so a lock on f still keeps out every process that opens
// the path
func sameFile(f *os.File, path string) bool {
	mine, err := f.Stat()
	if err != nil {
		return false
	}
	named, err := os.Lstat(path)
	return err == nil && os.SameFile(mine, named)
}

// breakLock moves the lock file at path away when the path still points to the file that f has open and the file still keeps raw, a
// dead holder's record. breakLock holds a lock file for the break meanwhile, so two processes never break one lock twice and never
// remove a fresh file that another breaker made. It returns false when another process broke or replaced the file first
func breakLock(f *os.File, path, raw string) (bool, error) {
	release, ok, err := TryLock(path + breakEnding)
	if err != nil || !ok {
		return false, err
	}
	defer release()
	if !sameFile(f, path) {
		return false, nil
	}
	if _, now := recorded(f); now != raw {
		return false, nil
	}
	if err := discard(path); err != nil {
		return false, err
	}
	return true, nil
}

// lockWait is one wait in the system for a lock, with its result.
type lockWait struct {
	f    *os.File
	done chan struct{}
	err  error
	// sys keeps what the system writes into during the wait, here on the heap with the wait
	sys lockSys
}

// idleWaits stores, by path, the waits that callers no longer want.
var idleWaits = struct {
	sync.Mutex
	byPath map[string]*lockWait
}{byPath: map[string]*lockWait{}}

// shareLook is the pause between attempts at a lock on a share, where no wait is left in the system.
const shareLook = 2 * time.Second

// AwaitLock takes the lock at path, waiting in the system until its holder releases it.
// On a share a blocking lock waits on a word from the server that can be lost, so there it asks again every shareLook.
func AwaitLock(ctx context.Context, path string) (release func(), err error) {
	// The folder comes first, because statfs needs a folder that exists
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	if untoldFolder(filepath.Dir(path)) {
		return pollLock(ctx, path)
	}
	idleWaits.Lock()
	w := idleWaits.byPath[path]
	delete(idleWaits.byPath, path)
	idleWaits.Unlock()
	if w == nil {
		f, err := openLock(path)
		if err != nil {
			return nil, err
		}
		w = &lockWait{f: f, done: make(chan struct{})}
		go func() {
			w.err = waitLock(w)
			close(w.done)
		}()
	}
	select {
	case <-w.done:
		if w.err != nil {
			w.f.Close()
			return nil, w.err
		}
		if ctx.Err() != nil {
			_ = unlock(w.f)
			w.f.Close()
			return nil, ctx.Err()
		}
		return hold(w.f), nil
	case <-ctx.Done():
		park(path, w)
		return nil, ctx.Err()
	}
}

// pollLock takes the lock at path with an attempt every shareLook, until ctx is done.
func pollLock(ctx context.Context, path string) (func(), error) {
	for {
		release, ok, err := TryLock(path)
		if err != nil || ok {
			return release, err
		}
		pause := time.NewTimer(shareLook)
		select {
		case <-ctx.Done():
			pause.Stop()
			return nil, ctx.Err()
		case <-pause.C:
		}
	}
}

// park leaves a wait for the next caller, and releases its lock if none comes.
func park(path string, w *lockWait) {
	idleWaits.Lock()
	parked := idleWaits.byPath[path] == nil
	if parked {
		idleWaits.byPath[path] = w
	}
	idleWaits.Unlock()
	go func() {
		<-w.done
		if parked {
			idleWaits.Lock()
			parked = idleWaits.byPath[path] == w
			if parked {
				delete(idleWaits.byPath, path)
			}
			idleWaits.Unlock()
			if !parked {
				return
			}
		}
		if w.err == nil {
			_ = unlock(w.f)
		}
		w.f.Close()
	}()
}

// OpenLocked opens the file at path, made with its folder when missing, and keeps its advisory lock until the file is closed. OpenLocked
// waits for the lock when wait is true, and otherwise returns false while another process or handle holds the lock. It serves a lock file
// that keeps its own data, which TryLock and Lock would overwrite
func OpenLocked(path string, wait bool) (*os.File, bool, error) {
	f, err := openLock(path)
	if err != nil {
		return nil, false, err
	}
	for {
		ok, err := tryLock(f)
		switch {
		case err != nil:
			f.Close()
			return nil, false, err
		case ok:
			return f, true, nil
		case !wait:
			f.Close()
			return nil, false, nil
		}
		time.Sleep(lockPoll)
	}
}

// NewLocked makes the lock file at path with its folder and takes its advisory lock, which lasts until the file is closed. NewLocked
// returns false, with the file removed again, when another handle took the lock while the file existed. A file already at the path is
// never opened and gives an error that matches fs.ErrExist: a process that locks a file through one handle never opens a second handle,
// because on some network file systems closing the second handle also releases the lock that the first handle took
func NewLocked(path string) (*os.File, bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL|noFollow, 0o666)
	if err != nil {
		return nil, false, err
	}
	ok, err := tryLock(f)
	if err != nil || !ok {
		f.Close()
		os.Remove(path)
		return nil, false, err
	}
	return f, true, nil
}

// openLock opens the lock file at path, made with its folder when missing, and refuses a link planted at the path
func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|noFollow, 0o666)
}

// hold stamps this process's pid in the locked file, so a process waiting on the file can report the holder, and returns the release
func hold(f *os.File) func() { return stamped(f, strconv.Itoa(os.Getpid())) }

// stamped writes text into the locked file after a pad byte, so a process waiting on the file can read the text while a Windows holder
// locks the first byte. stamped returns the release, which clears the file before it unlocks and does nothing when called again
func stamped(f *os.File, text string) func() {
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt([]byte(" "+text+"\n"), 0)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = f.Truncate(0)
			_ = unlock(f)
			f.Close()
		})
	}
}

// holder returns the pid that another live process stamped in a lock file, or zero when there is none. holder reads from offset one,
// past the first byte, which a Windows holder locks
func holder(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var buf [32]byte
	n, _ := f.ReadAt(buf[:], 1)
	fields := bytes.Fields(buf[:n])
	if len(fields) == 0 {
		return 0
	}
	pid, err := strconv.Atoi(string(fields[0]))
	if err != nil || pid <= 0 || pid == os.Getpid() || processGone(pid) {
		return 0
	}
	return pid
}

// TimeoutError is a lock wait that gave up once its timeout passed, with the pid that another live process stamped in the lock file,
// zero when unknown
type TimeoutError struct {
	Path    string
	Timeout time.Duration
	Holder  int
}

func (e *TimeoutError) Error() string {
	msg := "The lock file " + e.Path + " is locked by another process"
	if e.Timeout > 0 {
		msg = "The lock file " + e.Path + " stayed locked by another process for " + strs.About(e.Timeout)
	}
	if e.Holder > 0 {
		msg += ", probably process " + strconv.Itoa(e.Holder)
	}
	return msg + ". Try again once that process finishes."
}

// Unwrap lets errors.Is match os.ErrDeadlineExceeded
func (e *TimeoutError) Unwrap() error { return os.ErrDeadlineExceeded }
