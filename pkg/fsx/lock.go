package fsx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
// It returns a release function and true on success, or false if contended. It never deletes a lock file it could use, and it
// refuses a lock file that is unsafe to write into (UnsafeLockError) or that another account left and still holds (ForeignLockError).
func TryLock(path string) (release func(), ok bool, err error) {
	f, err := openLock(path)
	if err != nil {
		return nil, false, err
	}
	if ok, err = tryLock(f); err != nil || !ok {
		f.Close()
		return nil, false, err
	}
	if !stillNames(f, path) {
		// A stale lock replacement unlinked the file between the open and the lock: report contention so the caller tries again.
		_ = unlock(f)
		f.Close()
		return nil, false, nil
	}
	return hold(f), true, nil
}

// Lock acquires an advisory lock on path, polling until acquired, ctx is canceled, or timeout expires.
// A zero timeout attempts once; a negative timeout waits indefinitely until ctx completes. A lock file that a running process of
// another account holds is waited on like any other holder, and its ForeignLockError is returned if the wait ends first.
func Lock(ctx context.Context, path string, timeout time.Duration) (release func(), err error) {
	var expired <-chan time.Time
	if timeout >= 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	var (
		f    *os.File
		poll *time.Ticker
		// foreign is the refusal of the last open, while a running process of another account held the lock file.
		foreign error
		// fresh retries at once after a replaced lock file is reopened.
		fresh bool
	)
	for {
		if f == nil {
			if f, err = openLock(path); err != nil && !foreignHeld(err) {
				return nil, err
			}
			foreign = err
		}
		if f != nil {
			ok, err := tryLock(f)
			if err != nil {
				f.Close()
				return nil, err
			}
			switch {
			case ok && stillNames(f, path):
				return hold(f), nil
			case ok:
				// The path names a new file since this one was opened: lock that one instead.
				_ = unlock(f)
				f.Close()
				f = nil
				if !fresh {
					fresh = true
					continue
				}
			}
		}
		fresh = false
		if poll == nil {
			poll = time.NewTicker(lockPoll)
			defer poll.Stop()
		}
		select {
		case <-poll.C:
		case <-ctx.Done():
			closeLock(f)
			return nil, ctx.Err()
		case <-expired:
			closeLock(f)
			if f == nil && foreign != nil {
				return nil, foreign
			}
			return nil, &TimeoutError{Path: path, Timeout: timeout, Holder: holder(path)}
		}
	}
}

// closeLock closes f unless no lock file is open.
func closeLock(f *os.File) {
	if f != nil {
		f.Close()
	}
}

// foreignHeld reports whether err says that a running process of another account holds the lock file, which a waiting lock treats
// as contention.
func foreignHeld(err error) bool {
	var foreign *ForeignLockError
	return errors.As(err, &foreign) && foreign.Held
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
// On contention or timeout it returns held=false and the active holder's Record (or nil if unrecorded). A lock file that a running
// process of another account holds is waited on like any other holder, and its ForeignLockError is returned if the wait ends first.
func LockRecorded(ctx context.Context, path string, timeout time.Duration) (release func(), held bool, holder *Record, err error) {
	f, err := openRecord(path)
	if err != nil && !foreignHeld(err) {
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
		// foreign is the refusal of the last open, while a running process of another account held the lock file.
		foreign = err
	)
	for {
		if f == nil {
			if f, err = openRecord(path); err != nil && !foreignHeld(err) {
				return nil, false, holder, err
			}
			foreign = err
		}
		if f != nil {
			ok, err := tryLock(f)
			if err != nil {
				f.Close()
				return nil, false, holder, err
			}
			switch {
			case !sameFile(f, path):
				// Another process replaced or unlinked path, so this descriptor no longer guards it: open the file the path names.
				if ok {
					_ = unlock(f)
				}
				f.Close()
				f = nil
				seen.raw = ""
				if !fresh {
					fresh = true
					continue
				}
			case ok:
				return hold(f), true, nil, nil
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
					f = nil
					deadline = later(deadline, time.Now().Add(breakWait))
					fresh = true
					continue
				}
			}
		}
		fresh = false
		if bounded && !time.Now().Before(deadline) {
			if f == nil {
				return nil, false, holder, foreign
			}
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
			closeLock(f)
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

// Dead reports whether the process in r has definitely exited (missing PID, zombie on Linux or macOS, or mismatched start time).
// Ambiguous cases (nil record, out-of-range PID, foreign namespace, inaccessible process, or missing start time) return false.
func Dead(r *Record) bool {
	if r == nil {
		return false
	}
	alive, known := judged(r)
	return known && !alive
}

// judged reports whether the process in r still runs (alive), and whether this process can tell that from the PID and start time
// alone (known). It can when the Record was written in this PID namespace and its process has ended, or when both the Record and this
// system give the start time. Every other Record is unknown here.
func judged(r *Record) (alive, known bool) {
	if r.PID <= 0 || r.PID > math.MaxInt32 || !checkable(r.Namespace) {
		return false, false
	}
	ended, start, ok := lifeOf(r.PID)
	switch {
	case ended:
		return false, true
	case r.Ticks == nil || !ok:
		return false, false
	}
	return start == *r.Ticks, true
}

// Holding reports whether a live process holds the lock at path, with the Record the holder stamped into the lock file when it can be
// read. A Record this process can judge by PID and start time (judged) is judged that way, and the lock is not touched. A Record it
// cannot judge, written in another PID namespace or without a start time this system can compare, and a stamp it cannot parse, are
// settled by what the kernel says about the lock itself (lockedNow). A missing or empty lock file means that nothing holds the lock,
// since a holder stamps the file as soon as it takes the lock and empties it before it releases the lock. A lock file this account
// cannot open is reported as not held, because nothing about it can be learned without a descriptor.
func Holding(path string) (*Record, bool) {
	f, err := openLockFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	record, raw := recorded(f)
	if record == nil && raw == "" {
		return nil, false
	}
	if record != nil {
		if alive, known := judged(record); known {
			if alive {
				return record, true
			}
			return nil, false
		}
	}
	return record, lockedNow(f, path)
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

// alive reports whether r names a process that may still run in this PID namespace: one that has neither provably exited nor been
// replaced by another process under a recycled PID. A record written in another PID namespace or before the last boot names no
// process here, so only the lock itself can tell whether its holder lives.
func alive(r *Record) bool { return r != nil && checkable(r.Namespace) && !Dead(r) }

// ownRecord is this process's Record without the time of acquisition, read once: its PID, start time and PID namespace never change.
var ownRecord = sync.OnceValue(func() Record {
	r := Record{PID: os.Getpid()}
	r.Namespace, _ = namespace()
	if _, start, known := lifeOf(r.PID); known {
		r.Ticks = &start
	}
	return r
})

// hold writes this process's Record, acquired now, into f and returns an idempotent release function. The start time and PID
// namespace in it let a reader tell a live holder from a recycled PID.
func hold(f *os.File) func() {
	r := ownRecord()
	r.At = float64(time.Now().UnixNano()) / 1e9
	data, _ := json.Marshal(r)
	return stamped(f, string(data))
}

// Stamped reports whether path is an icebath lock file: either empty (unlocked) or a pad byte
// followed by a holder Record. Unrelated lock files (such as uv.lock, Cargo.lock, or flake.lock),
// missing paths, directories, and symlinks return false.
func Stamped(path string) bool {
	f, err := openLockFile(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	switch {
	case err != nil || !info.Mode().IsRegular():
		return false
	case info.Size() == 0:
		return true
	case info.Size() > recordMax+2:
		return false
	}
	record, _ := recorded(f)
	return record != nil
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

// idleWaits parks canceled lockWait instances by path for reuse by subsequent callers. Its map is made on the first park.
var idleWaits struct {
	sync.Mutex
	byPath map[string]*lockWait
}

// shareLook is the polling interval on remote or virtual filesystems where blocking locks may miss server notifications.
const shareLook = 2 * time.Second

// AwaitLock acquires the lock at path, blocking in the kernel until released or polling every shareLook on remote mounts. A lock file
// that a running process of another account holds is polled the same way until that process lets go and the stale file is replaced.
func AwaitLock(ctx context.Context, path string) (release func(), err error) {
	// Ensure the parent directory exists before statfs/mount checks.
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	if untoldFolder(filepath.Dir(path)) {
		return pollLock(ctx, path)
	}
	for {
		idleWaits.Lock()
		w := idleWaits.byPath[path]
		delete(idleWaits.byPath, path)
		idleWaits.Unlock()
		if w == nil {
			f, err := openLock(path)
			switch {
			case foreignHeld(err):
				return pollLock(ctx, path)
			case err != nil:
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
			if !stillNames(w.f, path) {
				// A stale lock replacement unlinked the file this wait locked: wait on the file the path names instead.
				_ = unlock(w.f)
				w.f.Close()
				continue
			}
			return hold(w.f), nil
		case <-ctx.Done():
			park(path, w)
			return nil, ctx.Err()
		}
	}
}

// pollLock polls TryLock at shareLook intervals until acquired or ctx is canceled. A lock file that a running process of another
// account holds counts as contention.
func pollLock(ctx context.Context, path string) (func(), error) {
	for {
		release, ok, err := TryLock(path)
		if ok || err != nil && !foreignHeld(err) {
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
		if idleWaits.byPath == nil {
			idleWaits.byPath = map[string]*lockWait{}
		}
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
// Unlike TryLock and Lock, it preserves existing file contents. When wait is false, it returns false immediately on contention. A
// waiting call waits only for holders of this account's lock file: a lock file that a running process of another account holds is
// refused at once with its ForeignLockError, since nothing bounds how long that process keeps it and this call has no context to end
// the wait.
func OpenLocked(path string, wait bool) (*os.File, bool, error) {
	var f *os.File
	for {
		if f == nil {
			var err error
			if f, err = openLock(path); err != nil {
				return nil, false, err
			}
		}
		ok, err := tryLock(f)
		switch {
		case err != nil:
			f.Close()
			return nil, false, err
		case ok && stillNames(f, path):
			return f, true, nil
		case ok:
			// The path names a new file since this one was opened: lock that one instead.
			_ = unlock(f)
			f.Close()
			f = nil
			continue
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
	f, err := openLockFile(path, os.O_RDWR|os.O_CREATE|os.O_EXCL, lockMode)
	if err != nil {
		return nil, false, err
	}
	ok, err := tryLock(f)
	if err != nil || !ok {
		f.Close()
		os.Remove(path)
		return nil, false, err
	}
	if !stillNames(f, path) {
		// Another process removed the new file and made its own between the create and the lock, so the lock guards nothing.
		_ = unlock(f)
		f.Close()
		return nil, false, nil
	}
	return f, true, nil
}

// openLock opens or creates the lock file at path without following symlinks, creating missing parent directories. It refuses a file
// that is unsafe to write into (tighten) and replaces, once, a stale lock file this account cannot use (replaceStale).
func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	sweepBroken(path)
	f, err := openChecked(path)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		return f, err
	}
	if retry, err := replaceStale(path, err); !retry {
		return nil, err
	}
	// A racer may create the fresh file first; both then contend for its lock as usual.
	return openChecked(path)
}

// openChecked opens or creates the lock file at path and refuses it when writing into it is unsafe (tighten).
func openChecked(path string) (*os.File, error) {
	f, err := openLockFile(path, os.O_RDWR|os.O_CREATE, lockMode)
	if planted(err) {
		return nil, &UnsafeLockError{Path: path}
	}
	if err != nil {
		return nil, err
	}
	if err := tighten(f, path); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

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

// holder returns the PID of the live process stamped in the lock file at path, or 0 when there is none or it is this process.
func holder(path string) int {
	if r := Holder(path); r != nil && r.PID != os.Getpid() {
		return r.PID
	}
	return 0
}

// Holder returns the Record that a lock holder stamped in the lock file at path when that process may still run in this PID
// namespace (alive), or nil when the file is missing or unstamped or its holder is gone. A holder that exits without releasing leaves
// its stamp behind, so the Record names the holder only while the lock is held (Locked).
func Holder(path string) *Record {
	f, err := openLockFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if r, _ := recorded(f); alive(r) {
		return r
	}
	return nil
}

// UnsafeLockError reports a lock file that icebath refused to write into: not a regular file this account owns, or a file with other
// hard links. Stamping the holder into it would truncate whatever someone placed at the lock path.
type UnsafeLockError struct {
	Path string
	// Linked is true when the file has other hard links.
	Linked bool
}

func (e *UnsafeLockError) Error() string {
	if e.Linked {
		return "The lock file " + e.Path + " has other hard links, so icebath did not write to it. Remove it and try again."
	}
	return "The lock file " + e.Path + " is not a regular file this account owns, so icebath did not use it. Remove it and try again."
}

// Unwrap lets errors.Is match fs.ErrPermission: the lock file is not this account's to use.
func (e *UnsafeLockError) Unwrap() error { return fs.ErrPermission }

// ForeignLockError reports a lock file this account can neither use nor replace, usually one icebath left while it ran as another
// account such as root. Held is true when a running process holds it; otherwise nothing proves it free.
type ForeignLockError struct {
	Path string
	Held bool
}

// Error returns platform-specific instructions for finding the lock holder or removing the lock file.
func (e *ForeignLockError) Error() string {
	return foreignHelp(e.Path, e.Held)
}

// Unwrap lets errors.Is match fs.ErrPermission: the lock file is not this account's to use.
func (e *ForeignLockError) Unwrap() error { return fs.ErrPermission }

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
