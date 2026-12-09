// Package extensions is the host of the extensions a profile installs: the catalog that offers them, the forms their code runs in, the
// kinds of things that code registers, the extensions of each profile's extensions folder with what they registered, installing, updating
// and removing them, and what they may ask of icebath under the grants of their manifests
package extensions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	extensionspackages "github.com/nickheyer/icebath/v2/internal/extensions/packages"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// What adds to the host: the forms the code of extensions runs in, and the kinds of things that code registers. One may also answer
// requests that code makes of icebath (Answerer)
type Registrant interface {
	Runtimes() []Runtime
	Kinds() []Kind
}

// Forms, kinds and answers fixed once they are registered
type Parts struct {
	Run   []Runtime
	Take  []Kind
	Serve []Answer
}

func (p Parts) Runtimes() []Runtime { return p.Run }
func (p Parts) Kinds() []Kind       { return p.Take }
func (p Parts) Answers() []Answer   { return p.Serve }

// Kind of thing the code of an extension registers, such as a tool: what a user calls one, and the message one holds, whose type names
// the kind in the protocol
type Kind struct {
	Noun string
	Spec proto.Message
	// Each is a slash command, shown with its slash
	Slash bool
	// Word the grants of a manifest name under kinds for its code to bring the kind, which reaches far enough to be a matter of trust, such
	// as being the agent's memory. Empty for a kind every extension brings
	Grant string
	// What an extension that brings the kind may do, one sentence a user reads where it is installed, on its page and in the audit
	Trust string
	// Taken only from an extension installed from the catalog at an official or verified entry
	Vetted bool
	// Each serves one session at a time, so an extension a project keeps may bring it to the sessions working in that project alone
	Project bool
	// Its variables are icebath's alone, as those of icebath's own of the kind are, such as a chat app's or a provider's: no command the
	// agent runs gets a variable an extension that brings it declares as its own, and no passthrough list gives one. An extension brings a
	// kind of trust its manifest grants, and any other kind its code offered to register
	Private bool
	// What is wrong with one registration of the kind that its spec reading does not say, a whole sentence each that a validation and
	// Doctor tell whoever wrote the extension, such as a voice that streams at no rate. nil for a kind with nothing more to check
	Faults func(spec proto.Message) []string
}

// Name of the kind in the protocol, the full name of the type of its spec
func (k Kind) Name() string { return string(k.Spec.ProtoReflect().Descriptor().FullName()) }

// Name of the kind whose spec is of the message's type
func KindOf(spec proto.Message) string { return string(spec.ProtoReflect().Descriptor().FullName()) }

// Runs the code of extensions of one form
type Runtime interface {
	// Form it runs, as a manifest's runtime names it
	Name() string
	// Starts the extension's code, the frames of the protocol read from and written to the process it answers
	Start(ctx context.Context, spec Spec) (Process, error)
}

// What a runtime starts
type Spec struct {
	Name string
	// Profile it runs for, the folder it is installed in and its own data folder
	Profile   string
	Dir, Data string
	Entry     []string
	// Environment of a program, as NAME=value
	Env []string
	// Command a program runs under, such as a sandbox
	Launcher []string
	// Most memory of a module, and the longest one call into it may run
	MemoryMB  int
	CallLimit time.Duration
	// Cache of the profile's compiled modules, closed with the host
	Cache *Cache
	// Where what the extension writes to its standard error goes
	Log io.Writer
}

// Code of one extension as it runs
type Process interface {
	// Frames the extension sends, and those sent to it
	io.Reader
	io.Writer
	// Ends it, its unload given the time it had
	Stop() error
	// Closed once it ended, with why
	Done() <-chan struct{}
	Err() error
}

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Extensions
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host the registry is nested in, through which plugins reach the extensions each profile installed
func (r *Registry) Host() *Extensions {
	return r.host
}

// Every form some registrant runs, in the order they were registered
func (r *Registry) Runtimes() []Runtime {
	var out []Runtime
	for _, registrant := range r.registrants {
		out = append(out, registrant.Runtimes()...)
	}
	return out
}

// Every kind some registrant takes, in the order they were registered
func (r *Registry) Kinds() []Kind {
	var out []Kind
	for _, registrant := range r.registrants {
		out = append(out, registrant.Kinds()...)
	}
	return out
}

// Runtime of the form, false when no registrant runs it
func (r *Registry) Runtime(name string) (Runtime, bool) {
	for _, runtime := range r.Runtimes() {
		if runtime.Name() == name {
			return runtime, true
		}
	}
	return nil, false
}

// Forms of code some registrant runs
func (r *Registry) Forms() []string {
	var out []string
	for _, runtime := range r.Runtimes() {
		out = append(out, runtime.Name())
	}
	return out
}

// The extensions of every profile, the code they run and what it registered
type Extensions struct {
	Registry
	config *config.Config
	// What the host serves extensions with itself: the guard of the files the profile's tools may read and write, the scan of installs, the
	// stores that say which profile each session is of, the environment of a profile's programs and the toolchain that builds extensions of
	// source
	tools    *tools.Registry
	skills   *skills.Registry
	sessions *sessions.Registry
	terminal *terminal.Terminal
	packages *packages.Packages
	// Requests extensions make that features answer: who hears of each, and how often each extension asks each
	requests requests
	mu       sync.Mutex
	// Extensions running, by profile and name
	guests map[guestKey]*Guest
	// Compiled modules of each profile
	caches map[string]*Cache
	// Told whenever how the extensions of a profile stand changed, such as one turned on, started or failing to start, what one registered
	// or an update found, by the number each was added under
	listeners map[int]func(profile string)
	listened  int
	// Inspections of sources waiting for the user's answer, by token
	reviews map[string]*review
	// Packs read and waiting for the user's word, by token
	packed map[string]*packReview
	// What the code of each extension used of its grants, what it offered to register and its calls that ran out of time
	used used
	// Slash commands of the profile, which a validation tells an extension's commands that are taken from. nil until main hands them over
	commands func(cfg *config.Config) []slash.Command
	// The extensions of the projects sessions work in: their guests, what was asked of the user and when each project was worked in
	projects placing
	// Updates the last checks found, by profile and name
	updates map[guestKey]Available
	// Profiles the host looks after in the background, each given its default extensions once as it is first seen and checked for updates
	// as often as its settings say: the one in use, one switched to or made, and every one whose extensions were asked for, as a window of
	// another process asks for those of the profile it works on
	attended map[string]bool
	// Fetches and installs under way in each profile's folder, which its folder must not move or go from under
	busy map[string]int
	// Settings of the requests being served that some extension asked as part of a load, by how many requests read each
	askers map[*config.Config]int
	// Extensions as last read from their folders, the styles as last read, and the catalog documents as last read from the files they are
	// kept in, each read again once its files changed
	folders  folders
	styles   byFile[[]byte]
	catalogs byFile[document]
	// Ended as the host closes, stopping what it runs in the background
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// roused wakes the update loop on an install, a removal, a settings change or a project's extensions starting
	roused chan struct{}
}

type guestKey struct{ profile, name string }

func New(cfg *config.Config, toolset *tools.Registry, sk *skills.Registry, tm *terminal.Terminal, pk *packages.Packages,
	stores *sessions.Registry) *Extensions {
	extensionsconfig.Register(cfg)
	extensionspackages.Register(pk)
	ctx, cancel := context.WithCancel(context.Background())
	h := &Extensions{config: cfg, tools: toolset, skills: sk, sessions: stores, terminal: tm, packages: pk, guests: map[guestKey]*Guest{},
		caches: map[string]*Cache{}, reviews: map[string]*review{}, updates: map[guestKey]Available{}, attended: map[string]bool{},
		busy: map[string]int{}, askers: map[*config.Config]int{}, listeners: map[int]func(profile string){}, ctx: ctx, cancel: cancel,
		roused: make(chan struct{}, 1)}
	h.Registry.host = h
	h.Registry.Register(Parts{Take: own})
	cfg.Register(sections{host: h})
	// The commands of a profile go without the variables its extensions of a private kind declare as their own
	tm.Register(&keeper{host: h, last: map[string]map[string][]string{}})
	// Looks after the profile in use as the sessions start, then checks the extensions of every profile looked after for updates
	stores.OnStart(h.Start)
	// The extensions of a project end once the last session working there is closed or deleted
	stores.OnRelease(h.released)
	return h
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (h *Extensions) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// Settings of the profile with the name, the one in use for none
func (h *Extensions) Config(profile string) *config.Config {
	if profile == "" {
		return h.config
	}
	return h.config.In(profile)
}

// Adds a function told the profile whenever how its extensions stand changed, such as what they registered, until the function it answers
// runs
func (h *Extensions) Listen(fn func(profile string)) (stop func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.listened++
	id := h.listened
	h.listeners[id] = fn
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.listeners, id)
	}
}

// Tells the listeners, in the order they were added, that how the extensions of the profile stand changed
func (h *Extensions) changed(profile string) {
	h.mu.Lock()
	ids := slices.Sorted(maps.Keys(h.listeners))
	listeners := make([]func(profile string), 0, len(ids))
	for _, id := range ids {
		listeners = append(listeners, h.listeners[id])
	}
	h.mu.Unlock()
	for _, fn := range listeners {
		fn(profile)
	}
}

// Runs fn behind the caller, waited for as the host closes. Nothing once the host is closing, so none is added while it waits
func (h *Extensions) Go(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() == nil {
		h.wg.Go(fn)
	}
}

// Stops the extensions of every profile as icebath exits, each given its unload, and closes the caches of compiled modules
func (h *Extensions) Close() error {
	h.mu.Lock()
	h.cancel()
	guests := make([]*Guest, 0, len(h.guests))
	for key, guest := range h.guests {
		guests = append(guests, guest)
		delete(h.guests, key)
	}
	h.mu.Unlock()
	var errs []error
	for _, guest := range guests {
		errs = append(errs, guest.Stop())
	}
	errs = append(errs, h.stopPlaced("")...)
	h.wg.Wait()
	h.mu.Lock()
	caches := h.caches
	h.caches = map[string]*Cache{}
	h.mu.Unlock()
	for _, cache := range caches {
		errs = append(errs, cache.Close())
	}
	return errors.Join(errs...)
}

// Stops the extensions of a profile, looks after it no longer, lets go of the reviews waiting for it with what they staged and closes its
// cache of compiled modules, before its folder moves or once it is deleted
func (h *Extensions) Stop(profile string) error {
	h.mu.Lock()
	var guests []*Guest
	for key, guest := range h.guests {
		if key.profile == profile {
			guests = append(guests, guest)
			delete(h.guests, key)
		}
	}
	delete(h.attended, profile)
	cache := h.caches[profile]
	delete(h.caches, profile)
	h.mu.Unlock()
	h.drop(profile)
	// What was read of the profile's folder goes with it
	cfg := h.Config(profile)
	h.folders.keep(Folder(cfg), nil)
	h.styles.keep(Folder(cfg), nil)
	h.catalogs.keep(cacheFolder(cfg, "catalogs"), nil)
	var errs []error
	for _, guest := range guests {
		errs = append(errs, guest.Stop())
	}
	errs = append(errs, h.stopPlaced(profile)...)
	if cache != nil {
		errs = append(errs, cache.Close())
	}
	return errors.Join(errs...)
}

// Marks a fetch, a check for updates or an install under way in the profile's folder until the function it answers runs
func (h *Extensions) working(profile string) func() {
	h.mu.Lock()
	h.busy[profile]++
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.busy[profile]--; h.busy[profile] <= 0 {
			delete(h.busy, profile)
		}
	}
}

// Why the profile's folder must not move or go now, empty when it may: extensions are being fetched into it
func (h *Extensions) Holds(profile string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.busy[profile] > 0 {
		return fmt.Sprintf("Extensions for the profile %s are being fetched. Wait for that to finish before you rename or delete the profile.",
			profile)
	}
	return ""
}

// Lets go of a deleted profile's extensions, the reviews waiting for it and the updates found for them. Its folder goes with the profile
func (h *Extensions) Delete(profile string) error {
	err := h.Stop(profile)
	h.mu.Lock()
	for key := range h.updates {
		if key.profile == profile {
			delete(h.updates, key)
		}
	}
	h.mu.Unlock()
	return err
}

// Moves the updates found for a profile's extensions to its new name once its folder moved. Its extensions start again under that name
func (h *Extensions) Move(old, renamed string) ([]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, available := range h.updates {
		if key.profile == old {
			delete(h.updates, key)
			h.updates[guestKey{renamed, key.name}] = available
		}
	}
	return nil, nil
}

// Stops one extension of a profile, which starts again the next time it is needed
func (h *Extensions) stopOne(profile, name string) error {
	h.mu.Lock()
	guest := h.guests[guestKey{profile, name}]
	delete(h.guests, guestKey{profile, name})
	h.mu.Unlock()
	if guest == nil {
		return nil
	}
	err := guest.Stop()
	h.changed(profile)
	return err
}

// Cache of the compiled modules of the profile, made the first time a module of it starts
func (h *Extensions) cache(cfg *config.Config) *Cache {
	h.mu.Lock()
	defer h.mu.Unlock()
	profile := cfg.Profile()
	cache := h.caches[profile]
	if cache == nil {
		cache = &Cache{Dir: cacheFolder(cfg, "modules")}
		h.caches[profile] = cache
	}
	return cache
}

// Compiled code of the modules of one profile: its folder, and what the runtime of modules keeps open of it until the host closes it
type Cache struct {
	Dir     string
	mu      sync.Mutex
	held    any
	release func() error
	closed  bool
}

// What the runtime keeps open of the folder, made by open the first time with what lets it go as the cache closes. nil once the cache
// closed or when open fails
func (c *Cache) Hold(open func(dir string) (held any, release func() error, err error)) any {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	if c.held == nil {
		held, release, err := open(c.Dir)
		if err != nil {
			return nil
		}
		c.held, c.release = held, release
	}
	return c.held
}

func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	release := c.release
	c.held, c.release = nil, nil
	if release == nil {
		return nil
	}
	return release()
}
