// Package extensions manages profile-installed and project-local extensions, their runtimes, registrations, manifests, packs, and host requests.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	extensionspackages "github.com/lotekrelay/icebath/v2/internal/extensions/packages"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Registrant supplies extension runtimes and registration kinds, and may optionally implement Answerer to handle host requests.
type Registrant interface {
	Runtimes() []Runtime
	Kinds() []Kind
}

// Parts is a static Registrant implementation with fixed runtimes, kinds, and request handlers.
type Parts struct {
	Run   []Runtime
	Take  []Kind
	Serve []Answer
}

func (p Parts) Runtimes() []Runtime { return p.Run }
func (p Parts) Kinds() []Kind       { return p.Take }
func (p Parts) Answers() []Answer   { return p.Serve }

// Kind defines a capability type that extension code can register (such as a tool or command).
type Kind struct {
	Noun string
	Spec proto.Message
	// Slash marks command-style registrations displayed with a leading slash.
	Slash bool
	// Grant token required under manifest grants.kinds, or empty if unrestricted.
	Grant string
	// Single-sentence description of what this kind permits, shown in install reviews, in the extension's details, and in audits.
	Trust string
	// Vetted restricts registration to official or verified catalog extensions.
	Vetted bool
	// Project allows project-local extensions to register this kind for sessions in that project.
	Project bool
	// Private withholds env vars declared by extensions registering this kind from agent shell commands and env passthrough lists.
	Private bool
	// Optional validator returning user-facing error sentences for an invalid registration spec beyond protobuf decoding.
	Faults func(spec proto.Message) []string
}

// Name returns the full protobuf message name for this kind's spec.
func (k Kind) Name() string { return string(k.Spec.ProtoReflect().Descriptor().FullName()) }

// KindOf returns the full protobuf message name for spec.
func KindOf(spec proto.Message) string { return string(spec.ProtoReflect().Descriptor().FullName()) }

// Runtime starts extension processes for a given execution format.
type Runtime interface {
	// Name returns the runtime identifier used in extension manifests.
	Name() string
	// Start launches the extension process and returns a frame stream.
	Start(ctx context.Context, spec Spec) (Process, error)
}

// Spec describes the launch configuration passed to a Runtime.
type Spec struct {
	Name string
	// Profile, extension directory, and extension data directory.
	Profile   string
	Dir, Data string
	Entry     []string
	// Process environment variables formatted as NAME=value.
	Env []string
	// Optional wrapper command prefix (such as a sandbox launcher).
	Launcher []string
	// Module memory cap in MB and per-call timeout limit.
	MemoryMB  int
	CallLimit time.Duration
	// Per-profile compiled module cache, closed with the host.
	Cache *Cache
	// Destination for extension stderr output.
	Log io.Writer
}

// Process represents a running extension instance communicating over protocol frames.
type Process interface {
	// Frame stream I/O with the extension process.
	io.Reader
	io.Writer
	// Stop terminates the process after its unload grace period.
	Stop() error
	// Done closes when the process exits; Err returns the exit reason.
	Done() <-chan struct{}
	Err() error
}

type Registry struct {
	registrants []Registrant
	// Parent Extensions host when this registry is nested inside it.
	host *Extensions
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Host returns the parent Extensions host for a nested registry.
func (r *Registry) Host() *Extensions {
	return r.host
}

// Runtimes returns all registered runtimes in registration order.
func (r *Registry) Runtimes() []Runtime {
	var out []Runtime
	for _, registrant := range r.registrants {
		out = append(out, registrant.Runtimes()...)
	}
	return out
}

// Kinds returns all registered capability kinds in registration order.
func (r *Registry) Kinds() []Kind {
	var out []Kind
	for _, registrant := range r.registrants {
		out = append(out, registrant.Kinds()...)
	}
	return out
}

// Runtime looks up a registered runtime by name.
func (r *Registry) Runtime(name string) (Runtime, bool) {
	for _, runtime := range r.Runtimes() {
		if runtime.Name() == name {
			return runtime, true
		}
	}
	return nil, false
}

// Forms returns the names of all registered runtimes.
func (r *Registry) Forms() []string {
	var out []string
	for _, runtime := range r.Runtimes() {
		out = append(out, runtime.Name())
	}
	return out
}

// Extensions manages installed and project-local extensions across profiles.
type Extensions struct {
	Registry
	config *config.Config
	// Core services exposed to extensions and install workflows.
	tools    *tools.Registry
	skills   *skills.Registry
	sessions *sessions.Registry
	terminal *terminal.Terminal
	packages *packages.Packages
	// Tracks host request callbacks and rate limits.
	requests requests
	mu       sync.Mutex
	// Active guest processes keyed by profile and extension name.
	guests map[guestKey]*Guest
	// Per-profile compiled module caches.
	caches map[string]*Cache
	// State change subscribers keyed by registration ID.
	listeners map[int]func(profile string)
	listened  int
	// Pending install/update reviews keyed by token.
	reviews map[string]*review
	// Pending pack reviews keyed by token.
	packed map[string]*packReview
	// Runtime diagnostics: consumed grants, offered registrations, and call timeouts.
	used used
	// Callback returning profile slash commands for collision checks during validation.
	commands func(cfg *config.Config) []slash.Command
	// Project-local extension state, agreements, and guests.
	projects placing
	// Cached update check results keyed by profile and extension name.
	updates map[guestKey]Available
	// Profiles actively managed by background provisioning and update checks.
	attended map[string]bool
	// Enabled state of each installed extension of an attended profile as Turn, Install and Remove left it, to tell an edit of the
	// settings file that turns one on or off.
	enabled map[string]map[string]bool
	// Serializes turning an extension on or off with acting on an edit of the settings file that does.
	toggling sync.Mutex
	// Active fetch/install counts per profile to prevent concurrent rename or delete.
	busy map[string]int
	// Reference count of configs currently used inside an extension load request.
	askers map[*config.Config]int
	// File-backed caches for extension folders and catalog documents.
	folders  folders
	catalogs byFile[document]
	// Host lifecycle context and background task tracking.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// Wakes the background update and idle-sweep loop.
	roused chan struct{}
	// Cards and messages extensions posted, and the events they broadcast to clients.
	cards      cardBook
	posts      postBook
	broadcasts broadcasts
	// signIns holds the OAuth sign-ins waiting for their browser callback.
	signIns oauthFlows
	// Idle task runs this process started.
	idle idleRuns
	// Manifests read at catalog pins for presence checks.
	pins pins
}

type guestKey struct{ profile, name string }

func New(cfg *config.Config, toolset *tools.Registry, sk *skills.Registry, tm *terminal.Terminal, pk *packages.Packages,
	stores *sessions.Registry) *Extensions {
	extensionsconfig.Register(cfg)
	extensionspackages.Register(pk)
	ctx, cancel := context.WithCancel(context.Background())
	h := &Extensions{config: cfg, tools: toolset, skills: sk, sessions: stores, terminal: tm, packages: pk, guests: map[guestKey]*Guest{},
		caches: map[string]*Cache{}, reviews: map[string]*review{}, updates: map[guestKey]Available{}, attended: map[string]bool{},
		enabled: map[string]map[string]bool{}, busy: map[string]int{}, askers: map[*config.Config]int{},
		listeners: map[int]func(profile string){}, ctx: ctx, cancel: cancel, roused: make(chan struct{}, 1)}
	h.Registry.host = h
	h.Registry.Register(Parts{Take: own, Serve: h.hosted()})
	cfg.Register(sections{host: h})
	// Writing an extension's enabled setting through a guarded write turns the extension on or off as Turn does.
	cfg.Guard(extensionsconfig.Key, config.Guard{Write: h.writeEnabled})
	// Withhold private extension variables from child commands.
	tm.Register(&keeper{host: h, last: map[string]map[string][]string{}})
	// Show a skill that needs a desktop application only where an active extension's MCP server finds that application.
	sk.Register(appGate{host: h})
	// Start background provisioning and update checks when sessions start.
	stores.OnStart(h.Start)
	// Stop project extensions when the last session in that project closes.
	stores.OnRelease(h.released)
	return h
}

// Register adds a registrant, wiring nested registries back to this host.
func (h *Extensions) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// Config returns the configuration for profile, or the active profile if empty.
func (h *Extensions) Config(profile string) *config.Config {
	if profile == "" {
		return h.config
	}
	return h.config.In(profile)
}

// Listen subscribes fn to extension state change notifications and returns an unsubscribe function.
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

// changed notifies all listeners that extension state changed for profile.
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

// Go runs fn in the background if the host is still active, tracked by the shutdown wait group.
func (h *Extensions) Go(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ctx.Err() == nil {
		h.wg.Go(fn)
	}
}

// Close stops all extension processes across all profiles and closes module caches.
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

// Stop stops all extensions for profile, clears pending reviews, and closes its module cache before moving or deleting the profile.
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
	// Evict cached directory and catalog entries for this profile.
	cfg := h.Config(profile)
	h.folders.keep(Folder(cfg), nil)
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

// working marks a fetch, update check, or install in progress for profile until the returned callback runs.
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

// Holds returns a user-facing reason if profile cannot be renamed or deleted right now.
func (h *Extensions) Holds(profile string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.busy[profile] > 0 {
		return fmt.Sprintf("Extensions for profile %s are currently downloading. Wait for that to finish before renaming or deleting the profile.",
			profile)
	}
	return ""
}

// Delete stops a deleted profile's extensions and clears its pending reviews and update state.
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

// Move re-keys cached update entries after a profile is renamed.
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

// stopOne stops a single running extension guest for profile.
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

// cache returns or creates the compiled module cache for cfg's profile.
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

// Cache holds an opened runtime module cache handle for one profile until closed.
type Cache struct {
	Dir     string
	mu      sync.Mutex
	held    any
	release func() error
	closed  bool
}

// Hold lazily opens the module cache via open and returns the cached handle, or nil if closed or opening fails.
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
