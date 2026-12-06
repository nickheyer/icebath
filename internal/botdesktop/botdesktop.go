// The Bot Desktop: each profile's own headless screen, a TigerVNC and Xfce desktop on this machine or inside the terminal backend's
// sandbox, that computer use and the browser drive and that a user can take over, the agent's actions refused until they hand it back
package botdesktop

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	bdconfig "github.com/nickheyer/icebath/v2/internal/botdesktop/config"
	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// What a feature hears of a profile's screen: that it came up or went down, or changed hands, with its status as of then
type Registrant interface {
	Changed(cfg *config.Config, event Event)
}

// A change of a profile's screen
type Event struct {
	// Running or stopped, or another holder of the lease
	Kind string
	// The screen as of the change
	Running bool
	Display string
	Lease   Lease
}

// Kinds of change
const (
	Runtime = "status"
	Leased  = "lease"
)

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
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

// Host the registry is nested in
func (r *Registry) Host() *Desktop {
	return r.host
}

// The screens of every profile
type Desktop struct {
	Registry
	config   *config.Config
	terminal *terminal.Terminal
	browser  *browser.Browser
	// Facts probed of each sandbox environment
	facts sync.Map

	mu sync.Mutex
	// Install slots held by profile folder, by the release of their lock
	installing map[string]func()
	// Containers asked whether they still run
	alive map[string]aliveEntry
	// Profiles whose screens are watched for changes made outside this process, by name, and what was last seen of each
	watched  map[string]*config.Config
	seen     map[string]mark
	watching bool
	lastIdle time.Time
	// files watches the files of the watched screens, nil until the first watch
	files *fsx.Watch
	// What the launcher of each watched profile's screen was last told of the idle stop, by name
	told map[string]telling
	// Watch streams told of every change, by id
	listeners map[int]func(cfg *config.Config, event Event)
	listener  int
}

func New(cfg *config.Config, host *terminal.Terminal, b *browser.Browser) *Desktop {
	bdconfig.Register(cfg)
	d := &Desktop{config: cfg, terminal: host, browser: b, installing: map[string]func(){}, alive: map[string]aliveEntry{},
		watched: map[string]*config.Config{}, seen: map[string]mark{}, told: map[string]telling{},
		listeners: map[int]func(*config.Config, Event){}}
	d.Registry.host = d
	return d
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (d *Desktop) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = d
	}
	d.Registry.Register(registrant)
}

// Tells the watch streams and every registrant of a change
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

// Hears every change of a watched screen until the returned stop is called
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

// A lease change made here, as the watch would also find it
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

// What the watch last saw of a profile: the versions of its published variables, launcher record and lease (fsx.Settled), whether the
// first two and the lease were settled, as a file changed a moment ago may change again without its version moving, whether its launcher
// lived, the lease epoch, and what the screen was last read to be
type mark struct {
	env, launcher, lease    string
	settled, leaseSettled   bool
	alive                   bool
	epoch                   int64
	leaseKnown, known, read bool
	running                 bool
	display                 string
}

// How often the watch looks while a screen runs, how often it stops screens idle past their limit, and how long after the watch last told a
// screen's launcher of the idle stop the launcher leaves that stop to it
const (
	watchEvery = 500 * time.Millisecond
	idleEvery  = 30 * time.Second
	watchedFor = 3 * idleEvery
)

// watch watches the profile's screen from now, the watch started once for every profile. It looks as the system tells that a file of a
// watched screen changed (fsx.Watch), and every watchEvery while a screen runs, as its launcher may end with no file changing.
func (d *Desktop) watch(cfg *config.Config) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.watched[cfg.Profile()] = cfg
	if d.watching {
		d.files.Set(d.watchedFiles()...)
		return
	}
	d.watching = true
	d.files = fsx.NewWatch(d.watchedFiles()...)
	files := d.files
	go func() {
		for {
			d.pass()
			var timer *time.Timer
			var tick <-chan time.Time
			if d.running() || !files.Works() {
				timer = time.NewTimer(watchEvery)
				tick = timer.C
			}
			select {
			case <-files.Changed():
			case <-tick:
			}
			if timer != nil {
				timer.Stop()
			}
		}
	}()
}

// watchedFiles returns each watched screen's files that change when it starts, stops or is leased, with d.mu held.
func (d *Desktop) watchedFiles() []string {
	var out []string
	for _, cfg := range d.watched {
		dir := StateDir(cfg)
		out = append(out, filepath.Join(dir, "env"), filepath.Join(dir, "launcher.pid"), leasePath(cfg))
	}
	return out
}

// running reports whether the last pass found a watched screen whose launcher runs.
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

// One look at every watched screen: a lease that moved, a screen started or stopped outside this process or whose launcher died, the idle
// stop now and then, and what the screen's launcher reads of that stop told to it
func (d *Desktop) pass() {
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
	ctx := context.Background()
	for _, cfg := range profiles {
		if idleDue {
			if _, err := d.StopIfIdle(ctx, cfg); err != nil {
				log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Bot Desktop idle stop failed")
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
	// A file changed a moment ago is read again at each look until it settles, as a change right after it may keep its version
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
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Bot Desktop watch: status unreadable")
		return
	}
	running, display := published["DISPLAY"] != "", published["DISPLAY"]
	d.mu.Lock()
	m := d.seen[cfg.Profile()]
	same := m.read && m.running == running && m.display == display
	m.read, m.running, m.display = true, running, display
	d.seen[cfg.Profile()] = m
	d.mu.Unlock()
	// A read again of files that did not move tells only what differs from what was read before
	if !moved && same {
		return
	}
	d.tell(cfg, Event{Kind: Runtime, Running: running, Display: display, Lease: d.Lease(cfg)})
}

// One line telling the agent of its screen: running on a display with who holds it, or no longer running. Empty for a running screen
// whose display or holder is not known
func Note(running bool, display, holder string) string {
	if !running {
		return "Agent desktop: this profile's own headless desktop is no longer running. Do not refer to 'the agent desktop' or route GUI launches at " +
			"it. GUI apps from the terminal open on the user's own display again."
	}
	held := ""
	switch holder {
	case Human:
		held = "a human holds it, so do not drive the screen. Ask them or wait"
	case Agent:
		held = "you hold it"
	}
	if display == "" || held == "" {
		return ""
	}
	return fmt.Sprintf("Agent desktop: this profile's own headless desktop is RUNNING on display %s (%s). 'screen N' / ':N' / 'the agent desktop' / "+
		"'your screen' means THIS screen: GUI apps you launch from the terminal already open there (their DISPLAY is routed to it), and display "+
		"introspection (xrandr/xdotool/wmctrl) targets it. It is NOT the user's own display.", display, held)
}

// Line of the runtime environment block for the profile's running screen, empty while none runs
func (d *Desktop) Hint(ctx context.Context, cfg *config.Config) string {
	published, err := d.Published(ctx, cfg)
	if err != nil {
		return ""
	}
	return Note(true, published["DISPLAY"], d.Lease(cfg).Holder)
}

// Stops the deleted profile's screen and hands its lease back before its folder goes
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
		log.Warn().Str("profile", profile).Err(err).Msg("A profile's Bot Desktop could not be stopped")
	}
	d.mu.Lock()
	delete(d.watched, profile)
	delete(d.seen, profile)
	delete(d.told, profile)
	d.mu.Unlock()
	return nil
}

// Watches from now the screen of the profile icebath uses, one that ever ran: its launcher leaves the idle stop to this process while it
// runs, and a user's hold the launcher judged abandoned as it stopped the screen with no icebath running is handed back
func (d *Desktop) Use(profile string) error {
	if cfg := d.config.In(profile); fsx.IsDir(StateDir(cfg)) {
		d.watch(cfg)
	}
	return nil
}

// The screens as profiles come and go: a profile's stopped and its lease handed back before it is deleted or its folder moves to a new
// name, and the screen of the profile icebath uses watched
type Profiles struct{ Desktop *Desktop }

func (p Profiles) Delete(profile string) error { return p.Desktop.Delete(profile) }

func (p Profiles) Stop(profile string) error { return p.Desktop.Delete(profile) }

func (p Profiles) Use(profile string) error { return p.Desktop.Use(profile) }
