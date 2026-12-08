package config

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// followEvery is how often the files the settings come from are looked at unless the system's watch on them is trusted.
const followEvery = time.Second

// An Environment whose variables change with files of its own besides those of the settings, such as the mark a process leaves as it
// fetched the stores again: the files a follower of the settings of the profile looks at too
type Marked interface {
	Marks(c *Config) []string
}

// What follows the settings of one profile: called each time anything they come from changed since the stamp
type follower struct {
	config  *Config
	changed func()
	stamp   string
}

// The followers of the settings of one settings folder, the end of the one look that serves them all, nil while nothing follows, and what
// the last look found of each file they come from
type follows struct {
	mu        sync.Mutex
	followers map[*follower]bool
	stop      chan struct{}
	files     map[string]seenFile
	// What is told at once that what a profile reads changed (Fresh), whether Remote Config tells it too, and how many times it was told,
	// which the stamp of every follower holds, so a change no file shows, such as the stores of the environment fetched, is followed too
	freshMu sync.Mutex
	fresh   map[*freshHook]bool
	remote  sync.Once
	told    atomic.Int64
	// poked tells the look of this process's own changes to what the settings read (poke), made once
	pokeOnce sync.Once
	poked    chan struct{}
}

// One function given to Fresh
type freshHook struct {
	fresh func(profile string)
}

// An Environment that holds variables of its own for a profile besides its .env and this process's, such as those its secret stores
// supplied: the ones it holds now, fetching nothing and waiting on no fetch
type Supplying interface {
	Supplied(c *Config) map[string]string
}

// Variables the environment of the settings holds for their profile now besides its .env and this process's, such as those secret stores
// supplied, fetching nothing and waiting on no fetch. None when it holds none
func (c *Config) Supplied() map[string]string {
	supplying, ok := c.layer().(Supplying)
	if !ok {
		return nil
	}
	return supplying.Supplied(c)
}

// Whether reading the settings of their profile asks nothing of another computer: they come from files, or Remote Config's were fetched
// in this process already
func (c *Config) Local() bool {
	return !c.remote() || c.plane.Held(c.Profile())
}

// Calls fresh with the name of a profile each time something the settings of that profile read changes, empty for every profile, before
// anything reads the new value: a settings file, .env or administrator's file read again holds something else, the stores of the
// environment were fetched, or Remote Config gave new settings. What keeps something made from the values, such as the logs masking the
// secrets of a profile, drops it at once. fresh returns at once, reads no setting and takes no lock but its own
func (c *Config) Fresh(fresh func(profile string)) (stop func()) {
	h := &c.follows
	hook := &freshHook{fresh: fresh}
	h.remote.Do(func() {
		if c.plane != nil {
			c.plane.OnInstall(c.core.freshened)
		}
	})
	h.freshMu.Lock()
	if h.fresh == nil {
		h.fresh = map[*freshHook]bool{}
	}
	h.fresh[hook] = true
	h.freshMu.Unlock()
	return func() {
		h.freshMu.Lock()
		defer h.freshMu.Unlock()
		delete(h.fresh, hook)
	}
}

// Tells every function given to Fresh that something the profile reads changed, empty for every profile, before the new value is read:
// what the environment of the settings calls as it fetched its stores
func (c *Config) Freshened(profile string) {
	c.core.freshened(profile)
}

// Freshened for a reading of the settings, which may hold its own lock: the functions given to Fresh take none of the settings
func (c *core) freshened(profile string) {
	h := &c.follows
	h.told.Add(1)
	h.poke()
	h.freshMu.Lock()
	hooks := make([]*freshHook, 0, len(h.fresh))
	for hook := range h.fresh {
		hooks = append(hooks, hook)
	}
	h.freshMu.Unlock()
	for _, hook := range hooks {
		hook.fresh(profile)
	}
}

// Profile whose settings the file at the path is of: none for a file of the folder every profile shares, otherwise the profile of its
// folder
func (c *core) profileOfFile(path string) string {
	dir := filepath.Dir(path)
	if filepath.Dir(dir) == filepath.Join(c.dir, profiles) {
		return filepath.Base(dir)
	}
	return ""
}

// What a look found of a file the settings come from: its version, whether it was settled then (fsx.Settled), and the sum of what it held,
// read after the version, so a write in place that left the version as it was is told by what the file holds
type seenFile struct {
	version string
	settled bool
	sum     string
}

// .env beside the icebath program, found once, as the program does not move while it runs
var programEnv = sync.OnceValue(ProjectEnvPath)

// Calls changed each time anything the settings come from changes: the settings file every profile shares and the profile's own, its .env
// and .op.env, the .env beside the icebath program, the administrator's files, the files the stores of the environment mark their fetches
// in, what Remote Config holds and the settings registered. One look serves every follower of the settings folder as the system tells
// that one of those files changed (fsx.Watch), each file looked at once in it whatever follows it, and nothing looks while nothing follows.
// A file is read whole only as its version moves and while it changed too lately for the version to tell a further write in place
// (fsx.Settled). changed is called from that look, so it returns at once and waits on nothing. It may be called once more as stop returns
func (c *Config) Follow(changed func()) (stop func()) {
	f := &follower{config: c, changed: changed, stamp: c.stamp(map[string]string{})}
	h := &c.follows
	// Remote Config tells as it gives new settings, which counts as a change of what they read
	h.remote.Do(func() {
		if c.plane != nil {
			c.plane.OnInstall(c.core.freshened)
		}
	})
	h.mu.Lock()
	if h.followers == nil {
		h.followers = map[*follower]bool{}
	}
	h.followers[f] = true
	if h.stop == nil {
		h.stop = make(chan struct{})
		go c.core.looking(h.stop)
	}
	h.mu.Unlock()
	// A look that is already asleep watches only the earlier followers' files, so this wakes it to pick up the new follower's files
	h.poke()
	return sync.OnceFunc(func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.followers, f)
		if len(h.followers) == 0 && h.stop != nil {
			close(h.stop)
			h.stop = nil
		}
	})
}

// looking calls each follower whose settings changed, until stop closes. It looks when the system reports a change to a file the settings
// come from, and when this process changed what they read. It also looks once every followEvery unless the watch is trusted
// (fsx.Watch.Trusted): on a share, and until the watch has passed its proof in this process.
func (c *core) looking(stop chan struct{}) {
	h := &c.follows
	watch := fsx.NewWatch()
	defer watch.Close()
	for {
		// A look right after the watched paths changed catches what changed before their watch began
		for watch.Set(c.lookOnce()...) {
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(followEvery)
			tick = timer.C
		}
		stopped := false
		select {
		case <-stop:
			stopped = true
		case <-watch.Changed():
		case <-h.wake():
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

// wake returns the channel this process's own changes to what the settings read are told on.
func (h *follows) wake() chan struct{} {
	h.pokeOnce.Do(func() { h.poked = make(chan struct{}, 1) })
	return h.poked
}

// poke has the followers looked at again, as this process changed what their settings read.
func (h *follows) poke() {
	select {
	case h.wake() <- struct{}{}:
	default:
	}
}

// lookOnce looks at what the settings of every follower come from, calls each whose settings changed, and returns the files looked at.
func (c *core) lookOnce() []string {
	h := &c.follows
	h.mu.Lock()
	followers := make([]*follower, 0, len(h.followers))
	for f := range h.followers {
		followers = append(followers, f)
	}
	h.mu.Unlock()
	looked := map[string]string{}
	stamps := make([]string, len(followers))
	for i, f := range followers {
		stamps[i] = f.config.stamp(looked)
	}
	var changed []func()
	h.mu.Lock()
	for i, f := range followers {
		if h.followers[f] && stamps[i] != f.stamp {
			f.stamp = stamps[i]
			changed = append(changed, f.changed)
		}
	}
	// Cached file reads without any remaining follower are dropped. A follower that uses such a file again reads the file again
	for path := range h.files {
		if _, ok := looked[path]; !ok && len(followers) > 0 {
			delete(h.files, path)
		}
	}
	h.mu.Unlock()
	for _, call := range changed {
		call()
	}
	return slices.Collect(maps.Keys(looked))
}

// Stamp of one file the settings come from: its version and the sum of what it holds. The file is read again only when its version moved
// or the last look found it changed too lately to tell (fsx.Settled). Otherwise the sum the last look read serves, as any write since would
// have moved the version
func (h *follows) look(path string) string {
	version, settled := fsx.Settled(path)
	h.mu.Lock()
	held, ok := h.files[path]
	h.mu.Unlock()
	if !ok || !held.settled || held.version != version {
		held = seenFile{version: version, settled: settled, sum: heldSum(path, version)}
		h.mu.Lock()
		if h.files == nil {
			h.files = map[string]seenFile{}
		}
		h.files[path] = held
		h.mu.Unlock()
	}
	return held.version + "=" + held.sum
}

// Sum of what the file at path holds, read after its version was taken. Empty for a missing file
func heldSum(path, version string) string {
	if version == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "unread"
	}
	held := sha256.Sum256(data)
	return hex.EncodeToString(held[:])
}

// Stamp of everything the settings come from, each file looked at once for all the stamps of one look through looked
func (c *Config) stamp(looked map[string]string) string {
	shared, own := c.Files()
	env := c.EnvPath()
	op := ""
	if env != "" {
		op = filepath.Join(filepath.Dir(env), opFile)
	}
	paths := []string{shared, own, env, op, programEnv()}
	if dir := ManagedDir(); dir != "" {
		paths = append(paths, filepath.Join(dir, "config.yaml"), filepath.Join(dir, ".env"), filepath.Join(dir, declaredFile))
	}
	if marked, ok := c.layer().(Marked); ok {
		paths = append(paths, marked.Marks(c)...)
	}
	var b strings.Builder
	for _, path := range paths {
		if path == "" {
			continue
		}
		seen, ok := looked[path]
		if !ok {
			seen = c.follows.look(path)
			looked[path] = seen
		}
		b.WriteString(path)
		b.WriteString("=")
		b.WriteString(seen)
		b.WriteString("|")
	}
	name := c.Profile()
	c.mu.RLock()
	registered, held := c.registered, c.profiles[name]
	c.mu.RUnlock()
	b.WriteString(name)
	b.WriteString("|")
	b.WriteString(strconv.Itoa(registered))
	b.WriteString("|")
	b.WriteString(strconv.FormatInt(c.follows.told.Load(), 10))
	if remote, ok := held.(*remoteLayer); ok {
		b.WriteString("|")
		b.WriteString(strconv.Itoa(remote.profile.Installed()))
	}
	return b.String()
}
