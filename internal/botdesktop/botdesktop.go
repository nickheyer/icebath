// Package botdesktop manages each profile's headless Xfce desktop, on the server's computer or in the agent's command sandbox, with a
// control lease a human viewer takes from the agent and gives back.
package botdesktop

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	bdconfig "github.com/lotekrelay/icebath/v2/internal/botdesktop/config"
	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Registrant receives desktop lifecycle and lease change notifications.
type Registrant interface {
	Changed(cfg *config.Config, event Event)
}

// Event describes a desktop status or lease change.
type Event struct {
	// Kind is Runtime ("status") or Leased ("lease").
	Kind string
	// Current desktop status at the time of the event.
	Running bool
	Display string
	Lease   Lease
}

// Event kinds.
const (
	Runtime = "status"
	Leased  = "lease"
)

type Registry struct {
	registrants []Registrant
	// host is the parent Desktop host for nested registries, or nil on the root registry.
	host *Desktop
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Changed(cfg *config.Config, event Event) {
	for _, registrant := range r.registrants {
		registrant.Changed(cfg, event)
	}
}

// Host returns the parent Desktop host.
func (r *Registry) Host() *Desktop {
	return r.host
}

// Desktop manages per-profile headless desktops, sandboxes, and leases.
type Desktop struct {
	Registry
	config   *config.Config
	terminal *terminal.Terminal
	browser  *browser.Browser
	// Cached capabilities probed per sandbox environment.
	facts sync.Map

	mu sync.Mutex
	// Active install locks keyed by profile directory, mapping to their release callbacks.
	installing map[string]func()
	// Cached container liveness checks.
	alive map[string]aliveEntry
	// Watched profile configs and last-observed state snapshots.
	watched  map[string]*config.Config
	seen     map[string]mark
	watching bool
	lastIdle time.Time
	// File watcher for active desktop state files, initialized on first watch.
	files *fsx.Watch
	// Context for the state file watcher and the launcher reapers: Close ends it, then waits for them in group
	life  context.Context
	end   context.CancelFunc
	group sync.WaitGroup
	// Set by Close, after which no watcher or reaper starts
	closed bool
	// Last idle-stop rule sent to each watched profile's launcher.
	told map[string]telling
	// Active event subscribers keyed by ID.
	listeners map[int]func(cfg *config.Config, event Event)
	listener  int
}

func New(cfg *config.Config, host *terminal.Terminal, b *browser.Browser) *Desktop {
	bdconfig.Register(cfg)
	d := &Desktop{config: cfg, terminal: host, browser: b, installing: map[string]func(){}, alive: map[string]aliveEntry{},
		watched: map[string]*config.Config{}, seen: map[string]mark{}, told: map[string]telling{},
		listeners: map[int]func(*config.Config, Event){}}
	d.life, d.end = context.WithCancel(context.Background())
	d.Registry.host = d
	// GUI programs that commands on this computer start open on the running desktop instead of the user's own display.
	host.Register(routing{desktop: d})
	return d
}

// Register adds a registrant and binds nested registries to this host.
func (d *Desktop) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = d
	}
	d.Registry.Register(registrant)
}

// tell broadcasts an event to all subscribers and registrants.
func (d *Desktop) tell(cfg *config.Config, event Event) {
	d.mu.Lock()
	listeners := make([]func(*config.Config, Event), 0, len(d.listeners))
	for _, l := range d.listeners {
		listeners = append(listeners, l)
	}
	d.mu.Unlock()
	for _, l := range listeners {
		l(cfg, event)
	}
	d.Registry.Changed(cfg, event)
}

// Listen watches cfg and invokes hear on every desktop event until the returned stop function is called.
func (d *Desktop) Listen(cfg *config.Config, hear func(cfg *config.Config, event Event)) func() {
	d.watch(cfg)
	d.mu.Lock()
	d.listener++
	id := d.listener
	d.listeners[id] = hear
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.listeners, id)
		d.mu.Unlock()
	}
}

// leased records a local lease change and broadcasts a Leased event.
func (d *Desktop) leased(cfg *config.Config, l Lease) {
	d.watch(cfg)
	d.mu.Lock()
	m := d.seen[cfg.Profile()]
	m.epoch, m.leaseKnown = l.Epoch, true
	m.lease, m.leaseSettled = fsx.Settled(leasePath(cfg))
	d.seen[cfg.Profile()] = m
	d.mu.Unlock()
	d.tell(cfg, Event{Kind: Leased, Lease: l})
}

// mark tracks the last-seen state and file stability status of a watched profile.
type mark struct {
	env, launcher, lease    string
	settled, leaseSettled   bool
	alive                   bool
	epoch                   int64
	leaseKnown, known, read bool
	running                 bool
	display                 string
}

// Polling, idle-check, and launcher lease-grace intervals.
const (
	watchEvery = 500 * time.Millisecond
	idleEvery  = 30 * time.Second
	watchedFor = 3 * idleEvery
)

// watch starts watching cfg's state files and periodically checks running launchers, until Close. After Close it watches nothing.
func (d *Desktop) watch(cfg *config.Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.watched[cfg.Profile()] = cfg
	if d.watching {
		d.files.Set(d.watchedFiles()...)
		return
	}
	d.watching = true
	d.files = fsx.NewWatch(d.watchedFiles()...)
	files, ctx := d.files, d.life
	d.group.Go(func() {
		defer files.Close()
		for {
			d.pass(ctx)
			var timer *time.Timer
			var tick <-chan time.Time
			if d.running() || !files.Works() {
				timer = time.NewTimer(watchEvery)
				tick = timer.C
			}
			select {
			case <-ctx.Done():
			case <-files.Changed():
			case <-tick:
			}
			if timer != nil {
				timer.Stop()
			}
			if ctx.Err() != nil {
				return
			}
		}
	})
}

// Close ends the watcher of desktop state files and the reapers of launchers this process started, and waits for them: a pass in
// progress stops waiting on anything once Close begins. No watcher or reaper starts after it, and it is safe when none started. The
// desktops keep running, since each outlives the process that started it and stops on its own once idle.
func (d *Desktop) Close() error {
	d.mu.Lock()
	d.closed = true
	d.mu.Unlock()
	d.end()
	d.group.Wait()
	return nil
}

// reaper reports the end of a desktop launcher this process started.
type reaper struct {
	// Closed once the launcher ended and was reaped
	exited chan struct{}
	// Exit code the launcher ended with, -1 when a signal ended it or when unknown, set before exited closes
	code int
}

// watchedFiles returns the state file paths to watch for all monitored profiles (requires d.mu).
func (d *Desktop) watchedFiles() []string {
	var out []string
	for _, cfg := range d.watched {
		dir := StateDir(cfg)
		out = append(out, filepath.Join(dir, "env"), filepath.Join(dir, "launcher.pid"), leasePath(cfg))
	}
	return out
}

// running reports whether any watched desktop launcher is currently alive.
func (d *Desktop) running() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, m := range d.seen {
		if m.alive {
			return true
		}
	}
	return false
}

// pass checks all watched profiles for idle timeouts, state changes, and launcher idle rules, under the watcher's context ctx.
func (d *Desktop) pass(ctx context.Context) {
	d.mu.Lock()
	profiles := make([]*config.Config, 0, len(d.watched))
	for _, cfg := range d.watched {
		profiles = append(profiles, cfg)
	}
	idleDue := d.lastIdle.IsZero() || time.Since(d.lastIdle) >= idleEvery
	if idleDue {
		d.lastIdle = time.Now()
	}
	d.mu.Unlock()
	for _, cfg := range profiles {
		if ctx.Err() != nil {
			return
		}
		if idleDue {
			if _, err := d.StopIfIdle(ctx, cfg); err != nil {
				log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Agent desktop idle stop failed")
			}
		}
		d.look(ctx, cfg)
		d.inform(ctx, cfg)
	}
}

func (d *Desktop) look(ctx context.Context, cfg *config.Config) {
	dir := StateDir(cfg)
	_, alive := live(cfg)
	env, envSettled := fsx.Settled(filepath.Join(dir, "env"))
	launcher, launcherSettled := fsx.Settled(filepath.Join(dir, "launcher.pid"))
	lease, leaseSettled := fsx.Settled(leasePath(cfg))
	now := mark{env: env, launcher: launcher, lease: lease, settled: envSettled && launcherSettled, leaseSettled: leaseSettled, alive: alive,
		known: true}
	d.mu.Lock()
	before := d.seen[cfg.Profile()]
	now.epoch, now.leaseKnown = before.epoch, before.leaseKnown
	now.read, now.running, now.display = before.read, before.running, before.display
	d.seen[cfg.Profile()] = now
	d.mu.Unlock()
	// Re-read unsettled files until their version stabilizes.
	if now.lease != before.lease || !now.leaseSettled || !before.leaseSettled {
		l := d.Lease(cfg)
		d.mu.Lock()
		m := d.seen[cfg.Profile()]
		moved := m.leaseKnown && m.epoch != l.Epoch
		m.epoch, m.leaseKnown = l.Epoch, true
		d.seen[cfg.Profile()] = m
		d.mu.Unlock()
		if moved {
			d.tell(cfg, Event{Kind: Leased, Lease: l})
		}
	}
	moved := now.env != before.env || now.launcher != before.launcher || now.alive != before.alive
	if !before.known || !moved && now.settled && before.settled {
		return
	}
	published, err := d.Published(ctx, cfg)
	if err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Agent desktop watch: status unreadable")
		return
	}
	running, display := published["DISPLAY"] != "", published["DISPLAY"]
	d.mu.Lock()
	m := d.seen[cfg.Profile()]
	same := m.read && m.running == running && m.display == display
	m.read, m.running, m.display = true, running, display
	d.seen[cfg.Profile()] = m
	d.mu.Unlock()
	// Only emit an event if state actually changed when underlying files did not move.
	if !moved && same {
		return
	}
	d.tell(cfg, Event{Kind: Runtime, Running: running, Display: display, Lease: d.Lease(cfg)})
}

// Note formats a runtime environment notice for the agent about the desktop status, returning empty if display or holder is unknown.
func Note(running bool, display, holder string) string {
	if !running {
		return "Agent desktop: this profile's own headless desktop is no longer running. Do not refer to 'the agent desktop' or route GUI launches at " +
			"it. GUI apps from the terminal open on the user's own display again."
	}
	held := ""
	switch holder {
	case Human:
		held = "a human is in control, so do not drive the screen. Ask them or wait"
	case Agent:
		held = "you are in control"
	}
	if display == "" || held == "" {
		return ""
	}
	return fmt.Sprintf("Agent desktop: this profile's own headless desktop is RUNNING on display %s (%s). 'screen N' / ':N' / 'the agent desktop' / "+
		"'your screen' means THIS screen: GUI apps you launch from the terminal already open there (their DISPLAY is routed to it), and display "+
		"introspection (xrandr/xdotool/wmctrl) targets it. It is NOT the user's own display.", display, held)
}

// Hint returns the runtime environment line for a running desktop, or empty if stopped.
func (d *Desktop) Hint(ctx context.Context, cfg *config.Config) string {
	published, err := d.Published(ctx, cfg)
	if err != nil {
		return ""
	}
	return Note(true, published["DISPLAY"], d.Lease(cfg).Holder)
}

// Delete stops the desktop and releases its lease before removing a profile.
func (d *Desktop) Delete(profile string) error {
	if !Supported() || !d.config.Exists(profile) {
		return nil
	}
	cfg := d.config.In(profile)
	stopped, err := d.Stop(context.Background(), cfg, nil)
	if err == nil && stopped {
		_, err = d.Release(cfg, Handback{})
	}
	if err != nil {
		log.Warn().Str("profile", profile).Err(err).Msg("Failed to stop agent desktop for deleted profile")
	}
	d.mu.Lock()
	delete(d.watched, profile)
	delete(d.seen, profile)
	delete(d.told, profile)
	d.mu.Unlock()
	return nil
}

// Use watches the active profile's desktop if its state directory exists. After Close it does not start a watcher.
func (d *Desktop) Use(_ context.Context, profile string) error {
	if cfg := d.config.In(profile); fsx.IsDir(StateDir(cfg)) {
		d.watch(cfg)
	}
	return nil
}

// Profiles hooks profile deletion, rename, and activation into Desktop lifecycle management.
type Profiles struct{ Desktop *Desktop }

func (p Profiles) Delete(profile string) error { return p.Desktop.Delete(profile) }

func (p Profiles) Stop(profile string) error { return p.Desktop.Delete(profile) }

func (p Profiles) Use(ctx context.Context, profile string) error { return p.Desktop.Use(ctx, profile) }
