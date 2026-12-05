package fsx

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// Pause between attempts at a lock file another holder has
const lockPoll = 50 * time.Millisecond

// Takes the advisory lock of the lock file at path, made with its folder when missing and never opened through a link, without waiting:
// its release, or false while another process or handle holds it. The file itself is never removed, so a process waiting on it never holds
// the lock of a file gone from its folder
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

// Takes the advisory lock of the lock file at path, made with its folder when missing, waiting while another process or handle holds it
// until ctx is done or the timeout passes: a zero timeout tries once, a negative one waits for as long as it takes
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

// Opens the file at path, made with its folder when missing, holding its advisory lock until the file is closed: waiting for the lock when
// wait is true, otherwise false while another process or handle holds it. For a lock file that keeps data of its own, which TryLock and
// Lock would overwrite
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

// Makes the lock file at path with its folder and takes its advisory lock, held until the file is closed: false, the file removed again,
// when another handle took the lock in the moment the file was there. A file already at the path is never opened and is an error that
// is fs.ErrExist: a process that holds the lock of a file through one handle opens no second one, as closing a second handle lets the
// lock of the first go on some network file systems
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

func openLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE|noFollow, 0o666)
}

// Stamps this process's pid in the locked file after a pad byte, so a process waiting on it can name the holder, and answers the release,
// which does nothing when called again
func hold(f *os.File) func() {
	if f.Truncate(0) == nil {
		_, _ = f.WriteAt([]byte(" "+strconv.Itoa(os.Getpid())+"\n"), 0)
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

// Pid another live process stamped in a lock file, zero when there is none. Reading from offset one keeps clear of the byte a Windows
// holder has locked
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

// Lock wait that gave up once its timeout passed, with the pid another live process stamped in the lock file, zero when unknown
type TimeoutError struct {
	Path    string
	Timeout time.Duration
	Holder  int
}

func (e *TimeoutError) Error() string {
	msg := fmt.Sprintf("timed out after %s waiting for lock file %s", e.Timeout, e.Path)
	if e.Holder > 0 {
		msg += fmt.Sprintf(", probably locked by process %d", e.Holder)
	}
	return msg
}

// Lets errors.Is match os.ErrDeadlineExceeded
func (e *TimeoutError) Unwrap() error { return os.ErrDeadlineExceeded }
