package fsx

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// watchRetry is the shortest time between two attempts to watch a folder that could not be watched.
const watchRetry = 2 * time.Second

// proofWait limits how long the proof waits for the watch to report one change.
const proofWait = time.Second

// proofSettle is how long the proof waits after one change before it makes the next.
const proofSettle = 50 * time.Millisecond

// linkHops is how many links in a row a watched path is followed through.
const linkHops = 8

// Watch reports changes at a set of paths from the system's own notices.
// A file changes when it is written, made, renamed or removed, and a folder when an entry in it is.
// Changed gets one value for any number of changes since it was last read, so a caller that looks at the paths after each value misses
// nothing.
type Watch struct {
	changed chan struct{}
	mu      sync.Mutex
	paths   []string
	sys     *sysWatch
	closed  bool
	// names is true when the watch must not open any file
	names bool
	// whole is true while every folder that the paths need is watched
	whole bool
	// tried is the time when a folder that was not watched was last tried again
	tried time.Time
	// blind is true while a watched folder or file sits on a file system that may change without a notice here
	blind bool
	// broken is true once the system's notices can't be read any more
	broken bool
	// odd is true while one path could not be made absolute
	odd bool
}

// watchTarget lists the entries that a folder's watch looks for: all entries, or the entries with some names.
type watchTarget struct {
	all   bool
	names map[string]bool
}

// NewWatch starts watching the paths.
// It also reports writes in place to a file among them, and on systems with kqueue it opens that file to do so.
func NewWatch(paths ...string) *Watch {
	return newWatch(false, paths)
}

// NewNameWatch starts watching the paths for files that are made, replaced, renamed or removed, and never opens a file.
// A lock file needs this, because closing a second handle on it releases its lock on some network file systems.
// On systems with kqueue this watch does not report writes in place.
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

// fullPaths returns the paths as absolute paths, sorted and without repeats, and reports whether one could not be made absolute.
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

// Changed returns the channel that gets a value after the paths changed.
func (w *Watch) Changed() <-chan struct{} {
	return w.changed
}

// Works reports whether the system reports every change at the paths now.
// It returns false when the system has no notices, when a watched folder or file sits on a file system that may change without a notice
// here, when a folder could not be watched, and once the notices can't be read any more.
// The caller must then look on its own timer, and it must ask again on every turn because the answer changes while it runs.
// Changed gets a value whenever the answer turns false, so a sleeping caller wakes up and asks.
// Works tries an unwatched folder again, and it still returns false on that call so that the caller looks once more first.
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

// Trusted reports whether Works returns true and this system's watch has passed its proof in this process (proveWatch).
// The first call starts the proof on another goroutine, so Trusted returns false until the proof has passed.
// A caller must keep its own timer unless the watch is trusted when a missed change would break a promise to another process.
func (w *Watch) Trusted() bool {
	watchProof.once.Do(func() { go proveWatch() })
	works := w.Works()
	return works && watchProof.passed.Load()
}

// watchProof records the proof that this process runs once.
var watchProof struct {
	once   sync.Once
	passed atomic.Bool
}

// proveWatch checks that this system's watch really reports changes, in a private folder under the system's temporary folder.
// It makes a file, writes to it in place, replaces it by a rename, writes to the new file, and removes it.
// It then adds an entry to a watched folder, removes that folder, makes it again and adds an entry to the new one.
// The proof passes only when the watch reported every one of these changes within proofWait and still works at the end.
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
	// quiet waits until the notices for the change before are in, and then drops them, so each step hears only its own change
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
	passed := heard(named, func() error { return write(file) }) &&
		heard(named, func() error { return write(file) }) &&
		write(spare) == nil &&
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

// Set replaces the watched paths and reports whether they differ from the earlier ones.
// Changed gets a value when they differ, because a change before Set is only visible to a look after Set.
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

// armed watches the folders that the paths need. The caller holds w.mu.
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
	// A file system that may be a share gets a watch that opens nothing, because closing a second handle on a locked file can release
	// the lock there
	w.whole = w.sys.arm(targets, w.names || w.blind)
}

// Close stops the watch.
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

// tell sends one value on changed, and drops it while one waits.
func (w *Watch) tell() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

// rearm watches the folders that the paths need again, after a folder came or went.
// The system's reader calls tell after it, so the caller's next look comes after the new folders are watched.
func (w *Watch) rearm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.armed()
}

// fell records that a folder is not watched any more and wakes the caller.
// Works then returns false until it has watched the folder again.
func (w *Watch) fell() {
	w.mu.Lock()
	w.whole = false
	w.mu.Unlock()
	w.tell()
}

// broke records that the notices are lost for good and wakes the caller.
func (w *Watch) broke() {
	w.mu.Lock()
	w.broken = true
	w.mu.Unlock()
	w.tell()
}

// watchTargets returns the folders to watch for the paths, and the entries that each folder's watch looks for.
// A folder path is watched for all its entries. The nearest existing folder above each path is watched for the next name on the way
// to that path. Every folder further up is watched only for its own removal and renaming, because the path leads somewhere else
// after either.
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
		// A write through a link changes only the folder at the link's end, so every hop is watched under its own name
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

// linked returns the absolute path that the link at path points to, and "" when path is not a link.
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

// wants reports whether the target looks for a change to the named entry.
func (t *watchTarget) wants(name string) bool {
	return t != nil && (t.all || name == "" || t.names[name])
}

// self reports whether the folder is watched only for its own removal and renaming.
func (t *watchTarget) self() bool {
	return !t.all && len(t.names) == 0
}
