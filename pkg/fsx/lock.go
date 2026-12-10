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

// lockPoll is the polling interval when waiting on a contended lock file.
const lockPoll = 50 * time.Millisecond

// breakWait is the minimum wait on a fresh lock file after breaking an orphaned lock, ensuring live contenders resolve quickly.
const breakWait = 5 * time.Second

// breakEnding is the suffix for the sidecar lock file that serializes breaking a dead holder's lock.
const breakEnding = ".break"

// recordMax is the maximum byte length read for a lock holder Record.
const recordMax = 4096

// TryLock acquires an advisory lock on path without blocking, creating missing parent directories and refusing symlinks.
// It returns a release function and true on success, or false if contended. It never deletes the lock file.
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

// Lock acquires an advisory lock on path, polling until acquired, ctx is canceled, or timeout expires.
// A zero timeout attempts once; a negative timeout waits indefinitely until ctx completes.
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

// Record stores metadata for a lock holder inside a recorded lock file.
// The holder writes it on acquisition and truncates the file on release, so a non-empty contended file indicates an ungraceful exit.
type Record struct {
	// At is the Unix timestamp in seconds when the lock was acquired.
	At float64 `json:"acquired_at"`
	// PID is the holder process ID.
	PID int `json:"pid"`
	// Namespace identifies the PID scope (PID namespace + boot ID on Linux, boot UUID on macOS, MachineGuid on Windows, hostname elsewhere).
	Namespace string `json:"pidns,omitempty"`
	// Ticks is the holder process start time in OS units, or nil if unavailable.
	Ticks *int64 `json:"start_ticks"`
}

// LockRecorded acquires an advisory lock on path and writes this process's Record into the file.
// If Dead proves the recorded holder exited (e.g. an inherited descriptor kept the lock open), it breaks and replaces the lock file.
// On contention or timeout it returns held=false and the active holder's Record (or nil if unrecorded).
func LockRecorded(ctx context.Context, path string, timeout time.Duration) (release func(), held bool, holder *Record, err error) {
	f, err := openRecord(path)
	if err != nil {
		return nil, false, nil, err
	}
	bounded := timeout >= 0
	deadline := time.Now().Add(max(timeout, 0))
	var (
		// Previous dead holder records used to require two consecutive matching observations before breaking.
		seen suspicion
		// Allow one extra poll after the deadline when a dead holder was already observed once.
		grace = true
		// Retry immediately after reopening a replaced lock file.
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
			// Another process replaced or unlinked path, so this descriptor no longer guards it.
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

// suspicion tracks consecutive observations of a dead holder record before allowing a lock break.
// Requiring two identical reads one poll apart avoids breaking a lock where a new holder has not finished writing its record.
type suspicion struct {
	// raw is the dead record JSON observed on the previous attempt, or empty if none.
	raw string
	// broke limits a single LockRecorded wait to breaking at most one lock.
	broke bool
}

// weigh records the latest observed Record and reports whether the lock should be broken.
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

// later returns the later of two timestamps.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// Dead reports whether the process in r has definitely exited (missing PID, Linux zombie, or mismatched start time).
// Ambiguous cases (nil record, out-of-range PID, foreign namespace, inaccessible process, or missing start time) return false.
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

// checkable reports whether a PID recorded under stamp belongs to the local PID namespace.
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

// String formats the lock holder for diagnostics.
func (r *Record) String() string {
	if r == nil {
		return "an unknown process without a lock record"
	}
	text := "process " + strconv.Itoa(r.PID)
	if r.At <= 0 || r.At >= math.MaxInt64/1e9 {
		return text
	}
	if age := time.Since(time.Unix(0, int64(r.At*1e9))); age >= 0 {
		text += " (acquired " + strs.Rounded(age) + " ago)"
	}
	return text
}

// holdRecorded writes the current process's Record into f and returns a release callback.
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

// recorded reads and unmarshals the holder Record from f past the leading pad byte.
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

// sameFile reports whether path still resolves to the same underlying file as f.
func sameFile(f *os.File, path string) bool {
	mine, err := f.Stat()
	if err != nil {
		return false
	}
	named, err := os.Lstat(path)
	return err == nil && os.SameFile(mine, named)
}

// breakLock removes path under a sidecar break lock if path still matches f and still contains raw.
// It returns false if another process already broke or replaced the lock file.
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

// lockWait tracks an in-flight OS blocking lock request and its result.
type lockWait struct {
	f    *os.File
	done chan struct{}
	err  error
	// sys stores OS-specific heap memory written asynchronously during the wait.
	sys lockSys
}

// idleWaits parks canceled lockWait instances by path for reuse by subsequent callers.
var idleWaits = struct {
	sync.Mutex
	byPath map[string]*lockWait
}{byPath: map[string]*lockWait{}}

// shareLook is the polling interval on remote or virtual filesystems where blocking locks may miss server notifications.
const shareLook = 2 * time.Second

// AwaitLock acquires the lock at path, blocking in the kernel until released or polling every shareLook on remote mounts.
func AwaitLock(ctx context.Context, path string) (release func(), err error) {
	// Ensure the parent directory exists before statfs/mount checks.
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

// pollLock polls TryLock at shareLook intervals until acquired or ctx is canceled.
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

// park saves an abandoned lockWait for reuse and unlocks/closes it if no caller claims it.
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

// OpenLocked opens path (creating it and parent directories if missing) and acquires an advisory lock until closed.
// Unlike TryLock and Lock, it preserves existing file contents. When wait is false, it returns false immediately on contention.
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

// NewLocked atomically creates a new lock file at path (failing with fs.ErrExist if it already exists) and acquires its lock.
// Opening a second descriptor is avoided because closing it on some network filesystems releases the first descriptor's lock.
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

// openLock opens or creates path without following symlinks, creating missing parent directories.
func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|noFollow, 0o666)
}

// hold writes the current PID to f and returns an idempotent release function.
func hold(f *os.File) func() { return stamped(f, strconv.Itoa(os.Getpid())) }

// stamped writes text to f after a leading pad byte (so readers bypass Windows' locked byte 0) and returns an idempotent release function.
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

// holder reads the PID stamped in path (starting at byte 1) if that process is still alive, or returns 0.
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

// TimeoutError is returned when Lock exceeds its timeout, optionally identifying the holding PID.
type TimeoutError struct {
	Path    string
	Timeout time.Duration
	Holder  int
}

func (e *TimeoutError) Error() string {
	msg := "Lock file " + e.Path + " is in use by another process"
	if e.Timeout > 0 {
		msg = "Lock file " + e.Path + " remained locked by another process for " + strs.About(e.Timeout)
	}
	if e.Holder > 0 {
		msg += " (PID " + strconv.Itoa(e.Holder) + ")"
	}
	return msg + ". Wait for that process to finish and retry."
}

// Unwrap allows errors.Is to match os.ErrDeadlineExceeded.
func (e *TimeoutError) Unwrap() error { return os.ErrDeadlineExceeded }
