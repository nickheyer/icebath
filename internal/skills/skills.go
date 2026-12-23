package skills

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Kind defines how a source's skills are provisioned into a profile.
type Kind int

const (
	// Copied into each profile's skills directory and updated unless modified by the user.
	Seeded Kind = iota
	// Installed on demand from the skills hub.
	Offered
	// Served directly as read-only plugin skills under namespace:skill.
	Namespaced
)

// Source describes a set of skills contributed by a plugin or built-in package.
type Source struct {
	// Source identifier (e.g. "bundled", "official") and namespace prefix for Namespaced sources.
	Name string
	Kind Kind
	// Category directories containing skill subdirectories with SKILL.md files.
	Files fs.FS
	// On-disk root directory when loaded from disk rather than embedded assets.
	Dir string
}

type Registrant interface {
	// Sources returns skill sources for the given profile config.
	Sources(cfg *config.Config) []Source
}

// Shipper is a registrant that names the kinds of sources it can return, so a lookup for other kinds passes it by without asking for its
// sources, which may take work to build (such as writing a tree to disk).
type Shipper interface {
	// Ships reports whether Sources can return sources of kind.
	Ships(kind Kind) bool
}

// Runner submits user messages into an active session.
type Runner interface {
	// Submit queues text as the next user message in session, using display in session titles and transcripts.
	Submit(ctx context.Context, session, text, display string) error
}

// Shell provides environment variables, binary lookup, and remote execution info for skill commands.
type Shell interface {
	// Environment returns command environment variables for session, excluding sensitive credentials.
	Environment(cfg *config.Config, session string) map[string]string
	// Which resolves name against PATH in variables, returning empty if not found.
	Which(name string, variables map[string]string) string
	// Remote returns the remote execution backend name for cfg, or empty if running locally.
	Remote(cfg *config.Config) string
}

// Apps reports availability of external app integrations required by skills.
type Apps interface {
	// App reports whether name is an application an integration of cfg's profile declares, and whether it is offerable on this computer.
	App(cfg *config.Config, name string) (declared, offerable bool)
}

var ErrNoRunner = errors.New("Sessions are unavailable here, so the message was not sent.")

type Registry struct {
	registrants []Registrant
	// Shared process-wide state across nested registries.
	state *state
	once  sync.Once
}

// state holds shared caches and callbacks across Registry instances.
type state struct {
	mu sync.Mutex
	// Cached skill catalogs before the disabled and hidden filters, keyed by searched roots and settings
	catalogs map[string]catalogCache
	// In-flight catalog scans keyed by the same key
	scans map[string]*scanning
	// Catalog each filter variant last returned, keyed by catalog key and filters
	shown map[string]shownCatalog
	// Catalog scans run in this process, numbering each scan's listing
	serial uint64
	// LRU cache of rendered system prompt skill indexes.
	indexes indexMemo
	// Incremented on Forget to prevent caching stale scans.
	generation uint64
	// Digests of materialized embedded namespaced sources on disk.
	materialized map[string]string
	// Profile home directories synced in this process.
	synced map[string]bool
	// Deduplication keys for one-time warnings per process.
	told map[string]bool
	// Environment variables and credential files required by skills loaded per session.
	needs map[string]*needs
	// Open prompts for skill secrets and the clients listening for them, created on first use.
	secrets *secretAsks
	// Agent tool registry used for conditional visibility and Basic tool hints.
	tools *tools.Registry
	// Package manager used to install declared skill dependencies.
	packages *packages.Packages
	// Lifecycle hook dispatcher for skill usage and state changes.
	hooks *hooks.Hooks
	// Optional callback for one-time per-profile notifications.
	tell func(profile, text string)
	// Optional callback returning model provider key names withheld from skill child environments.
	providerKeys func(cfg *config.Config) []string
	// Carrier the skills change signal goes out on, nil until compose hands it over.
	changes atomic.Pointer[hooks.Changes]
	// Most recent Lock protection setting applied to OS protection for each profile, keyed by profile skills folder
	fenced sync.Map
	// When the operating system hold on locked skills reads the paths it holds, and what it holds first
	fencing fencing
}

func (r *Registry) shared() *state {
	r.once.Do(func() {
		if r.state == nil {
			r.state = &state{}
		}
	})
	return r.state
}

// Changing hands the skills host the carrier it raises a skills change on whenever a profile's skill set or a skill's content moves.
func (r *Registry) Changing(changes *hooks.Changes) {
	r.shared().changes.Store(changes)
}

// changed raises a skills change for profile, or for every profile when profile is empty, naming the skills that moved when known.
func (r *Registry) changed(profile string, names ...string) {
	r.shared().changes.Load().Raise(hooks.Change{Topic: hooks.ChangedSkills, Profile: profile, IDs: names})
}

// first returns true once per process for key, deduplicating repeated warnings.
func (r *Registry) first(key string) bool {
	st := r.shared()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.told[key] {
		return false
	}
	if st.told == nil {
		st.told = map[string]bool{}
	}
	st.told[key] = true
	return true
}

// sortedList returns a sorted copy of values.
func sortedList(values []string) []string {
	out := slices.Clone(values)
	slices.Sort(out)
	return out
}

func (r *Registry) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.state = r.shared()
	}
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Sources(cfg *config.Config) []Source {
	var sources []Source
	for _, registrant := range r.registrants {
		sources = append(sources, registrant.Sources(cfg)...)
	}
	return sources
}

// kind returns registered sources matching kind in registration order.
func (r *Registry) kind(cfg *config.Config, kind Kind) []Source {
	return r.sourcesOf(cfg, kind)
}

// sourcesOf returns the registered sources matching any kind in kinds, in registration order, searching nested registries. A Shipper that
// ships none of kinds is passed by without being asked for its sources.
func (r *Registry) sourcesOf(cfg *config.Config, kinds ...Kind) []Source {
	var out []Source
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			out = append(out, nested.sourcesOf(cfg, kinds...)...)
			continue
		}
		if shipper, ok := registrant.(Shipper); ok && !slices.ContainsFunc(kinds, shipper.Ships) {
			continue
		}
		for _, source := range registrant.Sources(cfg) {
			if slices.Contains(kinds, source.Kind) {
				out = append(out, source)
			}
		}
	}
	return out
}

// capability returns the first registrant implementing T, searching nested registries.
func capability[T any](r *Registry) (T, bool) {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			if found, ok := capability[T](nested); ok {
				return found, true
			}
			continue
		}
		if found, ok := registrant.(T); ok {
			return found, true
		}
	}
	var zero T
	return zero, false
}

// Submit queues text as the next user message in session.
func (r *Registry) Submit(ctx context.Context, session, text, display string) error {
	runner, ok := capability[Runner](r)
	if !ok {
		return ErrNoRunner
	}
	return runner.Submit(ctx, session, text, display)
}

type Skills struct {
	Registry
}

// New constructs a Skills registry, registers config options, and installs config write guards.
func New(cfg *config.Config, toolset *tools.Registry, pm *packages.Packages, points *hooks.Hooks) *Skills {
	s := &Skills{}
	s.shared().tools = toolset
	s.shared().packages = pm
	s.shared().hooks = points
	// Populate skill choices from the inspected profile's config.
	skillsconfig.Register(cfg, func(values *config.Config) []config.Option {
		scope := s.Scope(values, "")
		var options []config.Option
		for _, entry := range scope.Loadable(true) {
			options = append(options, config.Option{Value: entry.Load, Title: entry.Load, About: phrase(entry.Description)})
		}
		for _, p := range scope.Plugins() {
			options = append(options, config.Option{Value: p.Qualified(), Title: p.Qualified(), About: phrase(p.Description)})
		}
		return options
	}, SurfaceOptions)
	s.Guard(cfg)
	return s
}

// Telling registers a callback for one-time user notifications per profile.
func (s *Skills) Telling(tell func(profile, text string)) {
	s.shared().tell = tell
}

// ProviderKeys registers a callback returning model provider env var names withheld from skill child environments.
func (s *Skills) ProviderKeys(names func(cfg *config.Config) []string) {
	s.shared().providerKeys = names
}

// Basic returns offered tool names marked Basic for the active profile in offered order.
func (r *Registry) Basic(cfg *config.Config, offered []string) []string {
	registry := r.shared().tools
	if registry == nil {
		return nil
	}
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	basic := map[string]bool{}
	for _, def := range registry.Tools() {
		if _, seen := basic[def.Name]; seen || def.Schema == nil || def.Handler == nil || def.Profile != "" && def.Profile != profile {
			continue
		}
		basic[def.Name] = def.Basic
	}
	var out []string
	for _, name := range offered {
		if basic[name] && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// ProviderKeys returns uppercase model provider env var names withheld from skill commands.
func (r *Registry) ProviderKeys(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	names := r.shared().providerKeys
	if names == nil {
		return out
	}
	for _, name := range names(cfg) {
		if name = strings.ToUpper(strings.TrimSpace(name)); name != "" {
			out[name] = true
		}
	}
	return out
}

// phrase formats a skill description as a single line without a trailing period.
func phrase(description string) string {
	return strings.TrimSuffix(strs.Line(description), ".")
}
