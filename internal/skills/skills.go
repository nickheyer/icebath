package skills

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a source's skills reach a profile
type Kind int

const (
	// Copied into each profile's skills folder and kept up to date there, the user's own edits kept: the bundled skills
	Seeded Kind = iota
	// Installed into a profile's skills folder on request: the official optional skills the hub offers
	Offered
	// Served in place under the source's name, as name:skill, and never changed: a plugin's own skills
	Namespaced
)

// Skills a plugin contributes
type Source struct {
	// Name of the set, such as "bundled" or "official". The namespace of a namespaced source's skills
	Name string
	Kind Kind
	// Category folders over skill folders, each skill a folder holding a SKILL.md
	Files fs.FS
	// Folder the files are read from when they are on disk rather than in the binary, for messages
	Dir string
}

type Registrant interface {
	// Sources for the profile of the settings
	Sources(cfg *config.Config) []Source
}

// What runs sessions, the agent: takes text into a session as the user's next message to the model. A registrant that runs sessions says
// so by having this too
type Runner interface {
	// Sends the text to the model as the user's next message of the session, queued behind a reply in progress. Display is what the user
	// typed, which the session's title and transcript show in place of the text
	Submit(ctx context.Context, session, text, display string) error
}

// What runs the commands of skills on this machine, such as a shell snippet or a program a skill needs: the variables they get and the
// programs their search path holds. A registrant that runs them says so by having this too
type Shell interface {
	// Variables of a command run for a skill of the profile of the settings: the profile's own as its commands get them, without the
	// credentials commands may not see, with the toolchain of the client of the session named when one is
	Environment(cfg *config.Config, session string) map[string]string
	// Program the name resolves to on the search path of the variables, empty when it is on none
	Which(name string, variables map[string]string) string
	// Backend the commands of the profile of the settings run on when it is off this machine, by name. None for this machine
	Remote(cfg *config.Config) string
}

// What knows the apps a skill can require, such as a connected service: a skill requiring an app is offered only when the app is.
// A registrant that knows apps says so by having this too
type Apps interface {
	// Whether an app of the name is known, and whether it can be offered here
	App(name string) (declared, offerable bool)
}

var ErrNoRunner = errors.New("Sessions are unavailable here, so the message was not sent.")

type Registry struct {
	registrants []Registrant
	// What the host keeps across calls, shared with the registries nested in it
	state *state
	once  sync.Once
}

// What the host keeps across calls
type state struct {
	mu sync.Mutex
	// Scanned catalogs by the roots and settings they were scanned for
	catalogs map[string]catalogCache
	// Scans of catalogs going on, by the same key, which a listing that asks meanwhile waits for rather than scanning again
	scans map[string]*scanning
	// Lists of the skills index by the mark of what each was read from
	indexes indexMemo
	// Moves with every Forget, so a scan that began before one is not kept after it
	generation uint64
	// Namespaced sources written to disk, by name, with the digest of their files
	materialized map[string]string
	// Profile folders whose seeded skills were synced by this process
	synced map[string]bool
	// What was already told once, such as a shadowed skill or a quarantined project skill
	told map[string]bool
	// What the skills each session loaded need from the commands it runs, by session
	needs map[string]*needs
	// Tools of the agent, whose toolsets a skill's conditions name
	tools *tools.Registry
	// Package manager, which installs the tools a skill declares it needs
	packages *packages.Packages
	// Hook points that hear of each change of a skill's state its usage records
	hooks *hooks.Hooks
	// Tells the user on a profile something once, such as a write that waits for their approval. nil before it is handed over
	tell func(profile, text string)
	// Names of the model provider keys the commands of the profile of the settings never receive. nil before they are handed over
	providerKeys func(cfg *config.Config) []string
}

func (r *Registry) shared() *state {
	r.once.Do(func() {
		if r.state == nil {
			r.state = &state{}
		}
	})
	return r.state
}

// Whether the key is seen for the first time, so what it stands for is told once per process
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

// Sorted copy of a list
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

// Sources of the kind, in the order registered
func (r *Registry) kind(cfg *config.Config, kind Kind) []Source {
	return slices.DeleteFunc(r.Sources(cfg), func(source Source) bool { return source.Kind != kind })
}

// First registrant with the capability, looked for in nested registries too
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

// Sends the text to the model as the user's next message of the session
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

// Skills over the tools of the agent, whose toolsets a skill's conditions name, and the package manager that installs what they need
func New(cfg *config.Config, toolset *tools.Registry, pm *packages.Packages, points *hooks.Hooks) *Skills {
	s := &Skills{}
	s.shared().tools = toolset
	s.shared().packages = pm
	s.shared().hooks = points
	// The skills offered are those of the profile whose settings are read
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

// Hands the host what tells the user on a profile something once, where they look next, such as a write of a skill held for their
// approval
func (s *Skills) Telling(tell func(profile, text string)) {
	s.shared().tell = tell
}

// Hands the host what names the model provider keys a skill's commands never receive on a profile, as the child environment withholds
// them: the guard raises a skill's read of one, since the skill must then fetch the key some other way
func (s *Skills) ProviderKeys(names func(cfg *config.Config) []string) {
	s.shared().providerKeys = names
}

// Names of the offered tools whose definition, among the tools of the profile of the settings, sets Basic, in the order offered: the
// tools the skills index names as the first resort a skill still beats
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

// Model provider keys the commands of the profile of the settings never receive, by name in upper case. None before the host was handed
// them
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

// Description a skill's author wrote as a choice shows it: whole, one line, without the period that ends it
func phrase(description string) string {
	return strings.TrimSuffix(strs.Line(description), ".")
}
