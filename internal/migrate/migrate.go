// Package migrate imports configurations, memories, skills, and servers from other agent applications.
package migrate

import (
	"context"
	"slices"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Place identifies a source application's location on disk.
type Place struct {
	// Directory or file path.
	Path string
	// Short description, e.g. "Claude Code directory" or "export in Downloads".
	Label string
}

// Option represents a toggleable category of items offered by a source.
type Option struct {
	ID, Title, About string
	// Disabled by default unless explicitly requested.
	Off bool
	// Contains keys, tokens, or passwords.
	Keys bool
}

// Preset selects a named group of options instead of the source defaults.
type Preset struct {
	Name, Title string
	Options     []string
}

// Field describes a user-supplied input required or accepted by a source.
type Field struct {
	Name, Title, About string
	// True if the value is a local directory path.
	Folder bool
}

// Cleaned describes the result or preview of renaming a source directory.
type Cleaned struct {
	// Target path after renaming.
	To string
	// Summary of items inside the directory, shown before renaming.
	Held []string
}

// Setup contains the items, notes, and unsupported entries read from a source.
type Setup struct {
	Things []Thing
	// Informational notes displayed in the plan.
	Notes []string
	// Items not supported by icebath that were left untouched.
	Left []string
}

// Source defines an external agent application supported as an import source.
type Source struct {
	// Identifier used by records and /migrate (e.g. "claude-code", "codex").
	Name, Title string
	// Summary of importable data, e.g. "settings, memory, skills, MCP servers, and sessions".
	About string
	// Find returns existing source locations for the profile's environment, primary first.
	Find func(cfg *config.Config) []Place
	// Read inspects the source without modifying it, using pasted text and field values from ask.
	Read func(ctx context.Context, cfg *config.Config, place Place, ask Ask) (Setup, error)
	// Import option categories in display order.
	Options []Option
	Presets []Preset
	Fields  []Field
	// Running lists active processes for this application, or nil if unsupported.
	Running func(ctx context.Context) []string
	// Clean renames the source directory (or previews when dry is true), or nil if unsupported.
	Clean func(ctx context.Context, place Place, dry bool) (Cleaned, error)
	// Prompt sent to the source app to generate an export, or empty for direct file sources.
	Prompt string
	// True if the source accepts pasted export text.
	Pasted bool
}

// Option returns the Option matching id, or false if not found.
func (s Source) Option(id string) (Option, bool) {
	at := slices.IndexFunc(s.Options, func(o Option) bool { return o.ID == id })
	if at < 0 {
		return Option{}, false
	}
	return s.Options[at], true
}

// State describes how an incoming item compares with the target profile.
type State int

const (
	// Item does not exist in the profile yet.
	Fresh State = iota
	// Profile already matches the source item.
	Same
	// Profile has a conflicting value that requires a resolution.
	Differs
	// Item cannot be imported (see Why).
	Refused
)

// Settle specifies how to resolve an import conflict.
type Settle string

const (
	// Keep the existing profile value and skip the incoming item.
	Keep Settle = "keep"
	// Overwrite the existing profile value with the incoming item.
	Replace Settle = "replace"
	// Import the incoming item under a new name alongside the existing item.
	Rename Settle = "rename"
	// Merge incoming additions into the existing profile value.
	Merge Settle = "merge"
)

// Fit describes how an item would affect the target profile.
type Fit struct {
	State State
	// Action summary, e.g. "Adds MCP server github".
	Does string
	// Current profile value for conflicts, e.g. "Working directory is ~/work".
	Held string
	// Reason the item was refused.
	Why string
	// Human-readable destination path or location.
	To string
	// Available conflict resolutions other than Keep.
	Settles []Settle
	// Current profile digest for change detection, or empty for append-only kinds.
	Digest string
	// Advisory note shown before importing.
	Note string
	// Warning requiring explicit user opt-in (for example, risky patterns found by a scan).
	Ask string
}

// Did records the action taken when an item was imported.
type Did string

const (
	Added    Did = "added"
	Replaced Did = "replaced"
	Renamed  Did = "renamed"
	Merged   Did = "merged"
)

// Landed records what an import wrote so it can be tracked or undone.
type Landed struct {
	Did Did `json:"did"`
	// Target identifier (setting key, provider ID, file path, or renamed name).
	Name string `json:"name,omitempty"`
	// Previous value for undo (never contains secrets).
	Before any `json:"before,omitempty"`
	// Written value digest for undo and re-import comparison.
	Digest string `json:"digest,omitempty"`
	// Individual added entries or IDs (such as memory lines or session IDs) for selective undo.
	Parts []string `json:"parts,omitempty"`
	// Summary of the import action.
	Said string `json:"said"`
}

// Earlier returns the contents of rel from the pre-import snapshot, or false if absent.
type Earlier func(rel string) ([]byte, bool)

// Lander plans, applies, and undoes imports for a single Kind.
type Lander struct {
	Kind Kind
	// Evaluates how thing fits into cfg without making changes.
	Plan func(ctx context.Context, cfg *config.Config, thing Thing) Fit
	// Imports thing into cfg using the chosen conflict resolution.
	Land func(ctx context.Context, cfg *config.Config, thing Thing, settle Settle) (Landed, error)
	// Reverts an imported item while preserving subsequent local edits, returning a summary.
	Undo func(ctx context.Context, cfg *config.Config, landed Landed, earlier Earlier) (string, error)
}

type Registrant interface {
	// Sources returns the external agent sources supported by this registrant.
	Sources() []Source
}

// Taker is a registrant with a feature that imports items from other agents' setups. A registrant that only imports items returns an
// empty source list.
type Taker interface {
	Takes() []Lander
}

// Sources is a static Registrant providing a fixed slice of sources.
type Sources []Source

func (s Sources) Sources() []Source { return s }

// Landers is a static Taker providing a fixed slice of landers and no sources.
type Landers []Lander

func (Landers) Sources() []Source { return nil }

func (l Landers) Takes() []Lander { return l }

// Reader is an optional Registrant interface for components that read environment variables directly.
type Reader interface {
	// Reads returns a description of what uses variable name, or empty if unused.
	Reads(cfg *config.Config, name string) string
}

// Reads adapts a variable-lookup function into a Reader without sources.
type Reads func(cfg *config.Config, name string) string

func (Reads) Sources() []Source { return nil }

func (r Reads) Reads(cfg *config.Config, name string) string { return r(cfg, name) }

type Registry struct {
	registrants []Registrant
	// Parent Migrate instance when nested, or nil on the root.
	host *Migrate
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Sources returns all registered sources in registration order, deduplicated by name.
func (r *Registry) Sources() []Source {
	var out []Source
	for _, registrant := range r.registrants {
		for _, source := range registrant.Sources() {
			if !slices.ContainsFunc(out, func(s Source) bool { return s.Name == source.Name }) {
				out = append(out, source)
			}
		}
	}
	return out
}

// Takes returns all registered landers in registration order, deduplicated by kind.
func (r *Registry) Takes() []Lander {
	var out []Lander
	for _, registrant := range r.registrants {
		taker, ok := registrant.(Taker)
		if !ok {
			continue
		}
		for _, lander := range taker.Takes() {
			if !slices.ContainsFunc(out, func(l Lander) bool { return l.Kind == lander.Kind }) {
				out = append(out, lander)
			}
		}
	}
	return out
}

// Reads returns the first non-empty description of what reads environment variable name.
func (r *Registry) Reads(cfg *config.Config, name string) string {
	for _, registrant := range r.registrants {
		if reader, ok := registrant.(Reader); ok {
			if what := reader.Reads(cfg, name); what != "" {
				return what
			}
		}
	}
	return ""
}

// Host returns the parent Migrate instance for a nested registry.
func (r *Registry) Host() *Migrate {
	return r.host
}

// Source looks up a source by name.
func (r *Registry) Source(name string) (Source, bool) {
	sources := r.Sources()
	at := slices.IndexFunc(sources, func(s Source) bool { return s.Name == name })
	if at < 0 {
		return Source{}, false
	}
	return sources[at], true
}

// Looks up a lander by kind.
func (r *Registry) lander(kind Kind) (Lander, bool) {
	landers := r.Takes()
	at := slices.IndexFunc(landers, func(l Lander) bool { return l.Kind == kind })
	if at < 0 {
		return Lander{}, false
	}
	return landers[at], true
}

// Migrate coordinates source discovery, planning, importing, undoing, and import tracking across profiles.
type Migrate struct {
	Registry
	config   *config.Config
	profiles *profile.Profiles
	backup   *backup.Backup

	mu sync.Mutex
	// One-time notification callback set via Telling.
	tell func(profile, text string)
	// Active imports in this process keyed by record file path.
	busy map[string]bool
	// offered is set once Start began the offer, and closed once Close ran, after which Start begins nothing
	offered, closed bool
	// stop ends the offer, and offering counts it so Close waits for it
	stop     context.CancelFunc
	offering sync.WaitGroup
	// listeners hear the profile whose import record changed (Listen), and listened numbers them.
	listening sync.Mutex
	listeners map[int]func(profile string)
	listened  int
}

// Listen calls fn with the name of the profile whose import record was written, until stop is called. fn runs on the path that wrote
// the record, so it must return at once.
func (m *Migrate) Listen(fn func(profile string)) (stop func()) {
	m.listening.Lock()
	defer m.listening.Unlock()
	if m.listeners == nil {
		m.listeners = map[int]func(profile string){}
	}
	m.listened++
	id := m.listened
	m.listeners[id] = fn
	return func() {
		m.listening.Lock()
		defer m.listening.Unlock()
		delete(m.listeners, id)
	}
}

// keep writes record as cfg's import record and tells every listener that it changed.
func (m *Migrate) keep(cfg *config.Config, record Record) error {
	if err := write(cfg, record); err != nil {
		return err
	}
	m.listening.Lock()
	listeners := make([]func(profile string), 0, len(m.listeners))
	for _, fn := range m.listeners {
		listeners = append(listeners, fn)
	}
	m.listening.Unlock()
	for _, fn := range listeners {
		fn(cfg.Profile())
	}
	return nil
}

func New(cfg *config.Config, pr *profile.Profiles, bk *backup.Backup) *Migrate {
	migrateconfig.Register(cfg)
	m := &Migrate{config: cfg, profiles: pr, backup: bk, busy: map[string]bool{}}
	m.Registry.host = m
	m.Register(Landers{{Kind: File{}.Kind(), Plan: m.planFile, Land: m.landFile, Undo: m.undoFile}})
	return m
}

// Register adds a registrant, wiring nested registries to this Migrate host.
func (m *Migrate) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = m
	}
	m.Registry.Register(registrant)
}

// Telling sets the callback used to send one-time startup import notifications.
func (m *Migrate) Telling(tell func(profile, text string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tell = tell
}
