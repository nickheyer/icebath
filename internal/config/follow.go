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

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// followEvery is the polling interval when filesystem watches are not trusted.
const followEvery = time.Second

// Marked is an Environment with variables derived from external marker files watched by config followers.
type Marked interface {
	Marks(c *Config) []string
}

// follower represents a registered config change callback and its last observed stamp.
type follower struct {
	config  *Config
	changed func()
	stamp   string
	// Watch all profile directories and their config and env files rather than one view
	every bool
}

// follows coordinates config file watchers and change callbacks for a config directory.
type follows struct {
	mu        sync.Mutex
	followers map[*follower]bool
	stop      chan struct{}
	// ended is closed once the watcher that stop ends has returned, nil before any watcher ran
	ended chan struct{}
	files map[string]seenFile
	// Fresh callbacks and Remote Config change notifications.
	freshMu sync.Mutex
	fresh   map[*freshHook]bool
	remote  sync.Once
	told    atomic.Int64
	// poked wakes the watcher loop after in-process changes.
	pokeOnce sync.Once
	poked    chan struct{}
}

// freshHook wraps a Fresh callback.
type freshHook struct {
	fresh func(profile string)
}

// Local reports whether reading this profile requires no network call.
func (c *Config) Local() bool {
	return !c.remote() || c.plane.Held(c.Profile())
}

// Fresh registers a callback invoked with the profile name (or "" for all profiles) before any reader observes updated values.
// The callback must return immediately without reading settings or acquiring config locks.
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

// Freshened notifies all Fresh callbacks that the profile's values have changed.
func (c *Config) Freshened(profile string) {
	c.core.freshened(profile)
}

// Changes counts how often the values of any profile have changed since the process started. A caller that keeps something it worked
// out from settings compares the count to learn when to work it out again, without registering a Fresh callback it would have to stop.
func (c *Config) Changes() int64 {
	h := &c.follows
	// Push updates from Remote Config also increment the change counter.
	h.remote.Do(func() {
		if c.plane != nil {
			c.plane.OnInstall(c.core.freshened)
		}
	})
	return h.told.Load()
}

// freshened notifies Fresh callbacks and wakes Follow watchers without requiring config locks.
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

// profileOfFile returns the profile name for path, or "" if the file belongs to the shared config directory.
func (c *core) profileOfFile(path string) string {
	dir := filepath.Dir(path)
	if filepath.Dir(dir) == filepath.Join(c.dir, profiles) {
		return filepath.Base(dir)
	}
	return ""
}

// seenFile caches a watched file's version, settlement state, and SHA-256 checksum.
type seenFile struct {
	version string
	settled bool
	sum     string
}

// Follow invokes changed whenever any config file, .env file, managed file, secret marker, Remote Config state, or registered schema changes.
// A single shared watcher serves all followers, and changed runs on the watcher goroutine so it must not block.
func (c *Config) Follow(changed func()) (stop func()) {
	return c.follow(changed, false)
}

// FollowProfiles invokes changed whenever any shared file, managed file, profile directory list, or profile config or .env file changes.
// A single shared watcher serves all followers, and changed runs on the watcher goroutine so it must not block.
func (c *Config) FollowProfiles(changed func()) (stop func()) {
	return c.follow(changed, true)
}

func (c *Config) follow(changed func(), every bool) (stop func()) {
	f := &follower{config: c, changed: changed, stamp: c.stamp(map[string]string{}, every), every: every}
	h := &c.follows
	// Subscribe to Remote Config push updates as a config change source.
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
		stop, ended, before := make(chan struct{}), make(chan struct{}), h.ended
		h.stop, h.ended = stop, ended
		go func() {
			defer close(ended)
			// One watcher runs at a time: the one stopped before this one returns first.
			if before != nil {
				<-before
			}
			c.core.looking(stop)
		}()
	}
	h.mu.Unlock()
	// Wake the watcher loop so it picks up the new follower's watched paths.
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

// end stops the watcher that serves the followers and waits until it has returned, so no file is watched or read for a follower once
// the settings closed. A follower that stops later only leaves, and one that follows later starts a watcher again.
func (h *follows) end() {
	h.mu.Lock()
	if h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
	ended := h.ended
	h.mu.Unlock()
	if ended != nil {
		<-ended
	}
}

// looking polls watched files or waits for fsx.Watch events until stop is closed.
func (c *core) looking(stop chan struct{}) {
	h := &c.follows
	watch := fsx.NewWatch()
	defer watch.Close()
	for {
		// Re-check immediately after updating the watch list to catch changes made before watching started.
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

// wake returns the notification channel for in-process changes.
func (h *follows) wake() chan struct{} {
	h.pokeOnce.Do(func() { h.poked = make(chan struct{}, 1) })
	return h.poked
}

// poke triggers a watcher pass after an in-process config change.
func (h *follows) poke() {
	select {
	case h.wake() <- struct{}{}:
	default:
	}
}

// lookOnce checks all follower stamps, invokes callbacks for changed configs, and returns the watched file paths.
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
	every := false
	for i, f := range followers {
		stamps[i] = f.config.stamp(looked, f.every)
		every = every || f.every
	}
	var changed []func()
	h.mu.Lock()
	for i, f := range followers {
		if h.followers[f] && stamps[i] != f.stamp {
			f.stamp = stamps[i]
			changed = append(changed, f.changed)
		}
	}
	// Drop cached file entries that are no longer referenced by any active follower.
	for path := range h.files {
		if _, ok := looked[path]; !ok && len(followers) > 0 {
			delete(h.files, path)
		}
	}
	h.mu.Unlock()
	for _, call := range changed {
		call()
	}
	paths := slices.Collect(maps.Keys(looked))
	if every {
		paths = append(paths, filepath.Join(c.dir, profiles))
	}
	return paths
}

// look returns a combined version and SHA-256 stamp for path, reading the file only when its version changes or is unsettled.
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

// heldSum returns the SHA-256 hex digest of path, or "" if version is empty.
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

// stamp builds a composite change-detection stamp for all inputs affecting this Config (and all profiles when every is true).
func (c *Config) stamp(looked map[string]string, every bool) string {
	shared, own := c.Files()
	env := c.EnvPath()
	op := ""
	if env != "" {
		op = filepath.Join(filepath.Dir(env), opFile)
	}
	paths := []string{shared, own, env, op, ProjectEnvPath()}
	if dir := ManagedDir(); dir != "" {
		paths = append(paths, filepath.Join(dir, "config.yaml"), filepath.Join(dir, ".env"), filepath.Join(dir, declaredFile))
	}
	if marked, ok := c.layer().(Marked); ok {
		paths = append(paths, marked.Marks(c)...)
	}
	var listed []string
	if every {
		listed = c.Profiles()
		for _, name := range listed {
			view := c.In(name)
			_, profileOwn := view.Files()
			profileEnv := view.EnvPath()
			paths = append(paths, profileOwn, profileEnv)
			if profileEnv != "" {
				paths = append(paths, filepath.Join(filepath.Dir(profileEnv), opFile))
			}
			if marked, ok := view.layer().(Marked); ok {
				paths = append(paths, marked.Marks(view)...)
			}
		}
	}
	var b strings.Builder
	added := map[string]bool{}
	for _, path := range paths {
		if path == "" || added[path] {
			continue
		}
		added[path] = true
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
	if every {
		b.WriteString("profiles=")
		b.WriteString(strings.Join(listed, ","))
		b.WriteString("|")
	}
	name := c.Profile()
	c.mu.RLock()
	registered, held := c.registered, c.profiles[name]
	var remotes []string
	if every {
		for _, prof := range listed {
			if remote, ok := c.profiles[prof].(*remoteLayer); ok {
				remotes = append(remotes, prof+"="+strconv.Itoa(remote.profile.Installed()))
			}
		}
	}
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
	if len(remotes) > 0 {
		b.WriteString("|")
		b.WriteString(strings.Join(remotes, ","))
	}
	return b.String()
}
