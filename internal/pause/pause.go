// Package pause implements global and per-profile emergency stops. Active stops persist on disk so all icebath processes sharing a config
// directory observe them within seconds, halt running work, and hold automated tasks until resumed.
package pause

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pauseconfig "github.com/lotekrelay/icebath/v2/internal/pause/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// file stores an active stop in the shared config directory (global) or a profile directory (per-profile)
const file = "paused.json"

// fresh is the cache lifetime for stop files read from disk
const fresh = time.Second

// watchEvery is the polling interval when the filesystem watcher is not trusted
const watchEvery = 2 * time.Second

// watchFloor forces a periodic rescan of the config directory even when unchanged, catching external or unnotified stop files
const watchFloor = 30 * time.Second

// toldPattern and toldLeft control temporary marker files used to wake sibling watchers on profile-level stops
const (
	toldPattern = ".paused-*"
	toldLeft    = time.Minute
)

// Everything is the scope keyword for a global emergency stop
const Everything = "all"

// Stop describes an active emergency stop.
type Stop struct {
	// Target profile name, or empty when paused globally
	Profile string `json:"profile,omitempty"`
	// Actor who triggered the stop, if known
	By string    `json:"by,omitempty"`
	At time.Time `json:"at"`
	// Optional reason given when pausing
	Reason string `json:"reason,omitempty"`
}

// Scope returns a human-readable label for the stop target.
func (s Stop) Scope() string {
	if s.Profile == "" {
		return "icebath"
	}
	return "the profile " + s.Profile
}

// Since formats who triggered the stop, when it started, and the reason.
func (s Stop) Since() string {
	var parts []string
	if s.By != "" {
		parts = append(parts, "by "+s.By)
	}
	if !s.At.IsZero() {
		at := s.At.Local()
		when := at.Format("15:04")
		if y, m, d := at.Date(); y != time.Now().Year() || m != time.Now().Month() || d != time.Now().Day() {
			when = at.Format("2 Jan 15:04")
		}
		parts = append(parts, "since "+when)
	}
	said := strings.Join(parts, " ")
	if s.Reason != "" {
		said = strings.TrimSpace(said + ", for " + s.Reason)
	}
	return said
}

// Notice returns the message shown when a user interacts while paused.
func (s Stop) Notice() string {
	said := "⏸️ " + strs.Capital(s.Scope()) + " is paused"
	if since := s.Since(); since != "" {
		said += " " + since
	}
	return said + ". Nothing starts automatically and messages are dropped until /unpause."
}

// Engaged formats the confirmation message when a stop is activated or already active.
func Engaged(stop Stop, already, interrupted bool) string {
	if already {
		return strs.Capital(stop.Scope()) + " is already paused, " + stop.Since() + ". Run /unpause to resume."
	}
	said := "⏸️ " + strs.Capital(stop.Scope()) + " is paused"
	if stop.Reason != "" {
		said += ", for " + stop.Reason
	}
	said += ". Nothing starts automatically and chat app messages are dropped"
	if interrupted {
		said += ", and running replies and runs were stopped"
	}
	return said + ". Held jobs, webhooks, loops, and other scheduled work will resume after /unpause."
}

// Lifted formats the confirmation message after lifting one or more stops.
func Lifted(lifted []Stop, still Stop, held bool) string {
	if len(lifted) == 0 {
		if held {
			return "That stop is not active, though " + still.Scope() + " is paused " + still.Since() + "."
		}
		return "Nothing is paused here."
	}
	var names []string
	for _, stop := range lifted {
		names = append(names, stop.Scope())
	}
	said := "▶️ " + strs.Capital(strs.And(names)) + " resumed. Held work is starting again."
	if held {
		said += " " + strs.Capital(still.Scope()) + " is still paused, " + still.Since() + "."
	}
	return said
}

// Hold describes one category of work suspended while a stop is active.
type Hold struct {
	// Display title, such as "Scheduled jobs" or "Chat app messages"
	Title string
	// Behavior while paused and when resumed
	Resume string
	// Count of queued items, or -1 if unknown
	Waiting int
}

// Registrant reports work categories suspended while paused.
type Registrant interface {
	// Holds returns work categories for the given profile config
	Holds(cfg *config.Config) []Hold
}

// Halter cancels in-flight work when an emergency stop is activated.
type Halter interface {
	// Halt stops active work matching stop and returns the number of stopped items without blocking
	Halt(ctx context.Context, stop Stop) int
}

// Resumer restarts suspended work when a stop is lifted.
type Resumer interface {
	// Resume restarts work that was suspended by lifted if no other stop still covers it
	Resume(ctx context.Context, lifted Stop)
}

type Registry struct {
	registrants []Registrant
	// host points to the owning Pause instance (nil on the root host)
	host *Pause
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Pause instance for nested plugin registries.
func (r *Registry) Host() *Pause {
	return r.host
}

// Holds aggregates held work across all registered components.
func (r *Registry) Holds(cfg *config.Config) []Hold {
	var holds []Hold
	for _, registrant := range r.registrants {
		holds = append(holds, registrant.Holds(cfg)...)
	}
	return holds
}

// all flattens nested registries into a single slice of registrants.
func (r *Registry) all() []Registrant {
	var out []Registrant
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.all()...)
			continue
		}
		out = append(out, registrant)
	}
	return out
}

// Pause coordinates emergency stops across all icebath processes sharing a config directory.
type Pause struct {
	Registry
	config *config.Config

	// settling serializes local stop writes and watch reconciliation
	settling sync.Mutex

	mu sync.Mutex
	// read caches stop files by path with their read timestamps
	read map[string]reading
	// acted tracks active stops already processed locally, keyed by profile (empty for global)
	acted map[string]Stop
	// tell receives state change notifications for monitoring
	tell func(stop Stop, on bool)
	// changes tracks channels notified on stop transitions
	changes map[chan struct{}]bool
}

// Changes returns a channel signaled whenever a stop is activated or lifted, and a cleanup function.
func (p *Pause) Changes() (<-chan struct{}, func()) {
	changed := make(chan struct{}, 1)
	p.mu.Lock()
	if p.changes == nil {
		p.changes = map[chan struct{}]bool{}
	}
	p.changes[changed] = true
	p.mu.Unlock()
	return changed, func() {
		p.mu.Lock()
		delete(p.changes, changed)
		p.mu.Unlock()
	}
}

// reading caches a parsed stop file and its active state
type reading struct {
	stop Stop
	held bool
	at   time.Time
}

func New(cfg *config.Config) *Pause {
	p := &Pause{config: cfg, read: map[string]reading{}, acted: map[string]Stop{}}
	p.Registry.host = p
	pauseconfig.Register(cfg)
	return p
}

// Register adds a registrant, linking nested plugin registries to this host.
func (p *Pause) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = p
	}
	p.Registry.Register(registrant)
}

// Telling sets the callback invoked when stops are activated or lifted locally.
func (p *Pause) Telling(tell func(stop Stop, on bool)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tell = tell
}

// path returns the stop file path for profile, or the global stop file when empty.
func (p *Pause) path(profile string) string {
	if profile == "" {
		return filepath.Join(p.config.Dir(), file)
	}
	return filepath.Join(p.config.ProfileDir(profile), file)
}

// stop returns the cached stop state for profile, reloading from disk if older than fresh.
func (p *Pause) stop(profile string) (Stop, bool) {
	path := p.path(profile)
	p.mu.Lock()
	kept, ok := p.read[path]
	p.mu.Unlock()
	if ok && time.Since(kept.at) < fresh {
		return kept.stop, kept.held
	}
	stop, held := readStop(path, profile)
	p.mu.Lock()
	p.read[path] = reading{stop: stop, held: held, at: time.Now()}
	p.mu.Unlock()
	return stop, held
}

// readStop loads a stop file, treating unreadable or malformed files as active stops.
func readStop(path, profile string) (Stop, bool) {
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Stop{}, false
	case err != nil:
		log.Warn().Str("path", path).Err(err).Msg("Stop file could not be read, treating stop as active")
		return Stop{Profile: profile}, true
	}
	var stop Stop
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &stop); err != nil {
		log.Warn().Str("path", path).Err(err).Msg("Stop file is invalid, treating stop as active")
	}
	stop.Profile = profile
	return stop, true
}

// forget invalidates the cached reading for path.
func (p *Pause) forget(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.read, path)
}

// forgetAll clears all cached stop file readings.
func (p *Pause) forgetAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.read)
}

// Paused returns the active stop covering profile (checking global stops first), or false if none.
func (p *Pause) Paused(profile string) (Stop, bool) {
	if stop, held := p.stop(""); held || profile == "" {
		return stop, held
	}
	return p.stop(profile)
}

// Held returns the pause notice for profile, or empty if not paused.
func (p *Pause) Held(profile string) string {
	if stop, held := p.Paused(profile); held {
		return stop.Notice()
	}
	return ""
}

// Stops returns all active stops: the global stop first, followed by per-profile stops sorted by name.
func (p *Pause) Stops() []Stop {
	var stops []Stop
	if stop, held := p.stop(""); held {
		stops = append(stops, stop)
	}
	found, _ := filepath.Glob(filepath.Join(p.config.ProfileDir("*"), file))
	slices.Sort(found)
	for _, path := range found {
		if stop, held := p.stop(filepath.Base(filepath.Dir(path))); held {
			stops = append(stops, stop)
		}
	}
	return stops
}

// Scope resolves a scope argument ("all", "@profile", or profile name) to a profile name or empty for global.
func (p *Pause) Scope(word string) (string, error) {
	word = strings.TrimPrefix(strings.TrimSpace(word), "@")
	if word == "" || strings.EqualFold(word, Everything) {
		return "", nil
	}
	if !p.config.Exists(word) {
		return "", fmt.Errorf("Unknown profile %q. Specify an existing profile or \"all\".", word)
	}
	return word, nil
}

// Engage activates or updates a stop for profile (or global when empty), notifies sibling processes, and halts active work if configured.
func (p *Pause) Engage(ctx context.Context, profile, by, reason string) (Stop, bool, int, error) {
	if profile != "" && !p.config.Exists(profile) {
		return Stop{}, false, 0, fmt.Errorf("Unknown profile %q, so nothing was paused.", profile)
	}
	p.settling.Lock()
	defer p.settling.Unlock()
	stop := Stop{Profile: profile, By: strings.TrimSpace(by), At: time.Now(), Reason: strings.TrimSpace(reason)}
	before, already := p.stop(profile)
	if already {
		if stop.Reason == "" && stop.By == before.By {
			return before, true, 0, nil
		}
		stop.At = before.At
	}
	data, err := json.MarshalIndent(stop, "", "  ")
	if err != nil {
		return Stop{}, false, 0, err
	}
	path := p.path(profile)
	if err := fsx.Write(path, append(data, '\n'), 0o600); err != nil {
		return Stop{}, false, 0, fmt.Errorf("Could not write stop file %s: %v.", path, err)
	}
	p.forget(path)
	if profile != "" {
		p.told()
	}
	stopped := p.acting(context.WithoutCancel(ctx))
	return stop, already, stopped, nil
}

// Lift removes active stops for the given scopes and resumes suspended work.
func (p *Pause) Lift(ctx context.Context, scopes ...string) ([]Stop, error) {
	p.settling.Lock()
	defer p.settling.Unlock()
	var lifted []Stop
	var errs []error
	for _, profile := range scopes {
		stop, held := p.stop(profile)
		if !held {
			continue
		}
		path := p.path(profile)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("Could not lift stop on %s: %v.", stop.Scope(), err))
			continue
		}
		p.forget(path)
		lifted = append(lifted, stop)
		if profile != "" {
			p.told()
		}
	}
	p.acting(context.WithoutCancel(ctx))
	return lifted, errors.Join(errs...)
}

// told creates and removes a temporary file in the config directory so sibling watchers detect profile-level stop changes.
func (p *Pause) told() {
	f, err := os.CreateTemp(p.config.Dir(), toldPattern)
	if err != nil {
		log.Warn().Err(err).Msg("Could not notify sibling processes about profile stop, they will detect it on the next poll")
		return
	}
	f.Close()
	os.Remove(f.Name())
}

// leftTold cleans up stale notification marker files older than toldLeft.
func (p *Pause) leftTold() {
	found, _ := filepath.Glob(filepath.Join(p.config.Dir(), toldPattern))
	for _, path := range found {
		if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > toldLeft {
			os.Remove(path)
		}
	}
}

// Watch monitors stop files until ctx is canceled, reconciling changes made by other processes.
// Uses fsx.Watch when trusted, and otherwise polls every watchEvery (with a full rescan every watchFloor).
func (p *Pause) Watch(ctx context.Context) error {
	p.leftTold()
	// Watch stop files and poll every watchEvery unless the filesystem watch is trusted.
	watch := fsx.NewWatch()
	defer watch.Close()
	seen, trusted, whole, told := "", false, time.Now(), true
	for {
		p.mu.Lock()
		holding := len(p.acted) > 0
		p.mu.Unlock()
		stamp, settled := fsx.Settled(p.config.Dir())
		floor := !watch.Trusted() && time.Since(whole) >= watchFloor
		if told || stamp != seen || !trusted || holding || floor {
			seen, trusted, whole = stamp, settled, time.Now()
			if floor || told {
				p.leftTold()
			}
			p.forgetAll()
			p.settle(ctx)
		}
		// Add any newly created profile directories and rescan once for missed changes.
		if told = watch.Set(p.watched()...); told {
			continue
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(watchEvery)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
			told = true
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// watched returns all global and profile stop file paths plus the profiles directory.
func (p *Pause) watched() []string {
	paths := []string{p.path(""), p.config.ProfileDir("")}
	found, _ := filepath.Glob(p.config.ProfileDir("*"))
	for _, dir := range found {
		paths = append(paths, filepath.Join(dir, file))
	}
	return paths
}

// settle reconciles stop state under the settling lock.
func (p *Pause) settle(ctx context.Context) int {
	p.settling.Lock()
	defer p.settling.Unlock()
	return p.acting(ctx)
}

// acting diffs disk stop state against p.acted, halting work for new stops and resuming work for lifted stops.
func (p *Pause) acting(ctx context.Context) int {
	now := map[string]Stop{}
	for _, stop := range p.Stops() {
		now[stop.Profile] = stop
	}
	p.mu.Lock()
	var came, went []Stop
	for scope, stop := range now {
		if was, ok := p.acted[scope]; !ok || !was.At.Equal(stop.At) {
			came = append(came, stop)
		}
		p.acted[scope] = stop
	}
	for scope, stop := range p.acted {
		if _, ok := now[scope]; !ok {
			went = append(went, stop)
			delete(p.acted, scope)
		}
	}
	tell := p.tell
	if len(came)+len(went) > 0 {
		for changed := range p.changes {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}
	p.mu.Unlock()
	stopped := 0
	for _, stop := range came {
		log.Warn().Str("scope", stop.Scope()).Str("by", stop.By).Str("reason", stop.Reason).Msg("icebath paused: automated work disabled")
		if tell != nil {
			tell(stop, true)
		}
		if p.settingsOf(stop).GetBool(pauseconfig.Interrupt) {
			for _, registrant := range p.all() {
				if halter, ok := registrant.(Halter); ok {
					stopped += halter.Halt(ctx, stop)
				}
			}
		}
	}
	for _, stop := range went {
		log.Info().Str("scope", stop.Scope()).Msg("Stop lifted: resuming paused work")
		if tell != nil {
			tell(stop, false)
		}
		for _, registrant := range p.all() {
			if resumer, ok := registrant.(Resumer); ok {
				resumer.Resume(context.WithoutCancel(ctx), stop)
			}
		}
	}
	return stopped
}

// settingsOf returns the config view for the stop's profile, or the root config for a global stop.
func (p *Pause) settingsOf(stop Stop) *config.Config {
	if stop.Profile == "" {
		return p.config
	}
	return p.config.In(stop.Profile)
}
