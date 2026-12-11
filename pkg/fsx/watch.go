package fsx

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// watchRetry is the minimum interval between retry attempts for unwatched directories.
const watchRetry = 2 * time.Second

// proofWait bounds how long proveWatch waits for each filesystem notification.
const proofWait = time.Second

// proofSettle is the delay between proveWatch steps so prior events drain before the next mutation.
const proofSettle = 50 * time.Millisecond

// linkHops limits how many symlink hops watchTargets follows per path.
const linkHops = 8

// Watch monitors a set of file and directory paths for filesystem changes.
// Changed emits a coalesced signal whenever watched targets are created, modified, renamed, or deleted.
type Watch struct {
	changed chan struct{}
	mu      sync.Mutex
	paths   []string
	sys     *sysWatch
	closed  bool
	// names disables opening individual files (required for lock files on network shares).
	names bool
	// whole is true when every required directory is actively watched.
	whole bool
	// tried records the last retry timestamp for incomplete watches.
	tried time.Time
	// blind is true when any target resides on a filesystem without reliable local notifications.
	blind bool
	// broken is true after the OS watch backend fails permanently.
	broken bool
	// odd is true if any configured path could not be converted to an absolute path.
	odd bool
}

// watchTarget specifies which entry names inside a directory trigger notifications (all entries or specific names).
type watchTarget struct {
	all   bool
	names map[string]bool
}

// NewWatch starts watching paths for creation, modification, rename, and deletion (opening files on kqueue platforms).
func NewWatch(paths ...string) *Watch {
	return newWatch(false, paths)
}

// NewNameWatch watches paths for directory-level entry changes without opening files.
// Use this for lock files where closing a second descriptor releases the lock on some network filesystems.
// In-place file writes are not reported on kqueue platforms.
func NewNameWatch(paths ...string) *Watch {
	return newWatch(true, paths)
}

func newWatch(names bool, paths []string) *Watch {
	w := &Watch{changed: make(chan struct{}, 1), names: names}
	sys, err := newSysWatch(w)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		w.sys = sys
	}
	w.paths, w.odd = fullPaths(paths)
	w.armed()
	return w
}

// fullPaths normalizes paths to sorted, deduplicated absolute paths and reports whether any failed filepath.Abs.
func fullPaths(paths []string) (clean []string, odd bool) {
	for _, path := range paths {
		if path == "" {
			continue
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			odd = true
			continue
		}
		clean = append(clean, abs)
	}
	slices.Sort(clean)
	return slices.Compact(clean), odd
}

// Changed returns a channel signaled when watched paths change.
func (w *Watch) Changed() <-chan struct{} {
	return w.changed
}

// Works reports whether OS notifications currently cover all watched paths reliably.
// Callers must re-check Works on each iteration and fall back to polling whenever it returns false.
// When false due to missing directories, Works retries arming after watchRetry while still returning false once.
func (w *Watch) Works() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.sys == nil || w.closed || w.broken || w.odd {
		return false
	}
	if !w.whole {
		if now := time.Now(); now.Sub(w.tried) >= watchRetry {
			w.tried = now
			w.armed()
		}
		return false
	}
	return !w.blind
}

// Trusted reports whether Works is true and the process-wide self-test (proveWatch) has succeeded.
// The first call launches proveWatch asynchronously and returns false until the self-test finishes.
func (w *Watch) Trusted() bool {
	watchProof.once.Do(func() { go proveWatch() })
	works := w.Works()
	return works && watchProof.passed.Load()
}

// watchProof stores the result of the one-time OS watch self-test.
var watchProof struct {
	once   sync.Once
	passed atomic.Bool
}

// proveWatch verifies OS watch delivery end-to-end in a temporary directory before Trusted returns true.
func proveWatch() {
	dir, err := os.MkdirTemp("", "icebath-watch-")
	if err != nil {
		return
	}
	defer os.RemoveAll(dir)
	file, spare, sub := filepath.Join(dir, "file"), filepath.Join(dir, "spare"), filepath.Join(dir, "sub")
	if os.Mkdir(sub, 0o700) != nil {
		return
	}
	named, folder := NewWatch(file), NewWatch(sub)
	defer named.Close()
	defer folder.Close()
	write := func(path string) error {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Write([]byte{'.'}); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	// Drain any pending event from the previous mutation before performing the next one.
	quiet := func(w *Watch) {
		time.Sleep(proofSettle)
		select {
		case <-w.Changed():
		default:
		}
	}
	heard := func(w *Watch, change func() error) bool {
		quiet(w)
		if change() != nil {
			return false
		}
		select {
		case <-w.Changed():
			return true
		case <-time.After(proofWait):
			return false
		}
	}
	entry := filepath.Join(sub, "entry")
	// The first write creates the file and the second appends to it; both must be heard.
	passed := true
	for range 2 {
		passed = passed && heard(named, func() error { return write(file) })
	}
	passed = passed && write(spare) == nil &&
		heard(named, func() error { return os.Rename(spare, file) }) &&
		heard(named, func() error { return write(file) }) &&
		heard(named, func() error { return os.Remove(file) }) &&
		heard(folder, func() error { return write(entry) }) &&
		os.Remove(entry) == nil &&
		heard(folder, func() error { return os.Remove(sub) }) &&
		heard(folder, func() error { return os.Mkdir(sub, 0o700) }) &&
		heard(folder, func() error { return write(entry) })
	watchProof.passed.Store(passed && named.Works() && folder.Works())
}

// Set updates the watched path list, signaling Changed if the normalized set changed.
func (w *Watch) Set(paths ...string) bool {
	clean, odd := fullPaths(paths)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || slices.Equal(clean, w.paths) && odd == w.odd {
		return false
	}
	w.paths, w.odd = clean, odd
	w.armed()
	w.tell()
	return true
}

// armed attaches OS watches for w.paths; callers must hold w.mu.
func (w *Watch) armed() {
	if w.sys == nil || w.broken {
		return
	}
	targets := watchTargets(w.paths)
	w.blind = false
	for dir, target := range targets {
		w.blind = w.blind || !target.self() && untoldFolder(dir)
	}
	for _, path := range w.paths {
		w.blind = w.blind || untoldFile(path)
	}
	// Avoid opening files on remote/unknown filesystems because closing a second handle can release locks.
	w.whole = w.sys.arm(targets, w.names || w.blind)
}

// Close stops the watch and releases underlying OS resources.
func (w *Watch) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	if w.sys != nil {
		w.sys.close()
	}
}

// tell signals w.changed non-blockingly, coalescing multiple events into one pending notification.
func (w *Watch) tell() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

// rearm re-evaluates directory watches after a directory creation, rename, or removal.
func (w *Watch) rearm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.armed()
}

// fell marks the watch incomplete when a watched directory disappears and wakes callers.
func (w *Watch) fell() {
	w.mu.Lock()
	w.whole = false
	w.mu.Unlock()
	w.tell()
}

// broke marks the watch permanently failed and wakes callers to fall back to polling.
func (w *Watch) broke() {
	w.mu.Lock()
	w.broken = true
	w.mu.Unlock()
	w.tell()
}

// watchTargets computes the directory watches needed for paths: directory paths watch all entries, nearest existing parent
// directories watch specific child names, and ancestor directories watch for self-deletion or rename.
func watchTargets(paths []string) map[string]*watchTarget {
	out := map[string]*watchTarget{}
	target := func(dir string) *watchTarget {
		t := out[dir]
		if t == nil {
			t = &watchTarget{names: map[string]bool{}}
			out[dir] = t
		}
		return t
	}
	add := func(dir, name string) {
		if name == "" {
			target(dir).all = true
		} else {
			target(dir).names[name] = true
		}
		for up := filepath.Dir(dir); ; up = filepath.Dir(up) {
			target(up)
			if up == filepath.Dir(up) {
				break
			}
		}
	}
	for _, path := range paths {
		// Follow symlink chains up to linkHops because writes through a symlink only update the target directory.
		for hops := 0; path != "" && hops < linkHops; hops++ {
			if info, err := os.Stat(path); err == nil && info.IsDir() {
				add(path, "")
			}
			child := path
			for dir := filepath.Dir(child); ; dir, child = filepath.Dir(dir), dir {
				if info, err := os.Stat(dir); err == nil && info.IsDir() {
					add(dir, filepath.Base(child))
					break
				}
				if dir == filepath.Dir(dir) {
					break
				}
			}
			path = linked(path)
		}
	}
	return out
}

// linked returns the resolved symlink target for path, or "" if path is not a symlink.
func linked(path string) string {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return ""
	}
	to, err := os.Readlink(path)
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(to) {
		to = filepath.Join(filepath.Dir(path), to)
	}
	return filepath.Clean(to)
}

// wants reports whether t monitors changes for name (empty name always matches).
func (t *watchTarget) wants(name string) bool {
	return t != nil && (t.all || name == "" || t.names[name])
}

// self reports whether t only monitors the directory itself for deletion or rename.
func (t *watchTarget) self() bool {
	return !t.all && len(t.names) == 0
}
