package web

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webconfig "github.com/lotekrelay/icebath/v2/internal/web/config"
)

// Status strings displayed for web backends across pages and commands.
const (
	InUse         = "In use"
	InTurns       = "In use, taking turns"
	InSearches    = "In use for searches"
	InPages       = "In use for pages"
	Ready         = "Ready"
	FreeState     = "Free"
	NeedsKey      = "Needs an API key"
	NeedsAddress  = "Needs a server address"
	NeedsSignIn   = "Needs a sign-in"
	NeedsSettings = "Needs setup"
)

// Use specifies the capabilities assigned to a service.
type Use int

const (
	// Keep existing capability assignments when changing only the plan.
	Unchanged Use = iota
	Both
	Searches
	Pages
)

// Standing describes a backend's current status and active capabilities for a profile.
type Standing struct {
	// Current status string (one of the status constants above)
	State string
	// True if configured or available on a free plan
	Usable bool
	// Active capabilities and whether the backend rotates with other free services
	Searching, Reading, Rotating bool
	// Config key for the missing API key or server address when setup is incomplete
	Needs string
}

// Standing returns the current status and capability assignment for backend under cfg.
func (r *Registry) Standing(cfg *config.Config, backend Backend) Standing {
	searching, reading := r.Settled(cfg, Searching), r.Settled(cfg, Reading)
	rotating := slices.ContainsFunc(r.Rotation(cfg), func(free Backend) bool { return free.Name == backend.Name })
	s := Standing{
		Searching: backend.Search != nil && (searching == backend.Name || searching == "" && rotating),
		Reading:   backend.Extract != nil && (reading == backend.Name || reading == "" && rotating),
		Rotating:  rotating && (searching == "" || reading == ""),
	}
	switch {
	case backend.Set(cfg):
		s.State, s.Usable = Ready, true
	case backend.FreeReady(cfg) || slices.ContainsFunc(backend.Plans, func(p Plan) bool { return p.Key == "" && p.Prompt == "" }):
		s.State, s.Usable = FreeState, true
	default:
		s.State = NeedsSettings
		for _, plan := range backend.Plans {
			if s.State != NeedsSettings {
				break
			}
			switch _, setting, known := cfg.Setting(plan.Key); {
			case known && setting.Secret:
				s.State, s.Needs = NeedsKey, plan.Key
			case plan.Key != "":
				s.State, s.Needs = NeedsAddress, plan.Key
			case plan.Prompt != "":
				s.State = NeedsSignIn
			}
		}
	}
	switch {
	case s.Rotating && (s.Searching || s.Reading):
		s.State = InTurns
	case s.Searching && s.Reading:
		s.State = InUse
	case s.Searching:
		s.State = InSearches
	case s.Reading:
		s.State = InPages
	}
	return s
}

// InUse returns a one-sentence summary of the active search and page-extraction backends.
func (r *Registry) InUse(cfg *config.Config) string {
	search, searchTurns := r.answerer(cfg, Searching)
	read, readTurns := r.answerer(cfg, Reading)
	if !r.Available(cfg) || search == "" && read == "" && !searchTurns && !readTurns {
		return "No service is ready, so the agent can't search the web or read pages."
	}
	turns := "the free services take turns to "
	switch {
	case searchTurns && readTurns:
		return "The free services take turns to handle searches and read pages."
	case search == read:
		return search + " handles searches and reads pages."
	case searchTurns && read == "":
		return "The free services take turns to handle searches, and no service reads pages."
	case searchTurns:
		return read + " reads pages, and " + turns + "handle searches."
	case readTurns && search == "":
		return "The free services take turns to read pages, and no service handles searches."
	case readTurns:
		return search + " handles searches, and " + turns + "read pages."
	case search == "":
		return read + " reads pages, and no service handles searches."
	case read == "":
		return search + " handles searches, and no service reads pages."
	}
	return search + " handles searches, and " + read + " reads pages."
}

// answerer returns the configured backend title for capability, or reports whether free services rotate for it.
func (r *Registry) answerer(cfg *config.Config, capability Capability) (string, bool) {
	if name := r.Settled(cfg, capability); name != "" {
		if backend, ok := r.Backend(cfg, name); ok {
			return backend.Title, false
		}
		return name, false
	}
	if slices.ContainsFunc(r.Rotation(cfg), func(free Backend) bool { return free.serves(capability) }) {
		return "", true
	}
	return "", false
}

// Choose assigns name to use and updates its plan in cfg, returning a status summary.
// Free and auto apply to both capabilities and clear overrides. An empty plan leaves the tier unchanged.
func (r *Registry) Choose(cfg *config.Config, name string, use Use, plan string) (string, error) {
	writes := map[string]any{}
	switch name = normal(name); name {
	case "":
		return "", fmt.Errorf("Specify a web search service, %s, or %s.", webconfig.Free, webconfig.Auto)
	case webconfig.Free, webconfig.Auto:
		if use == Searches || use == Pages {
			return "", fmt.Errorf("%s applies to both searches and pages. Pick a specific service for one capability.", name)
		}
		writes[webconfig.Backend], writes[webconfig.SearchBackend], writes[webconfig.ExtractBackend] = name, nil, nil
		if err := write(cfg, writes); err != nil {
			return "", err
		}
		if name == webconfig.Auto {
			return "Web search is now Automatic. " + r.InUse(cfg), nil
		}
		return "Web search is now Free. " + r.InUse(cfg), nil
	}
	backend, ok := r.Backend(cfg, name)
	if !ok {
		return "", fmt.Errorf("No web search service named %s.", name)
	}
	switch {
	case use == Both && backend.Extract == nil:
		return "", fmt.Errorf("%s can't read pages, so it can't be used for searches and pages.", backend.Title)
	case use == Both && backend.Search == nil:
		return "", fmt.Errorf("%s can't search, so it can't be used for searches and pages.", backend.Title)
	case use == Searches && backend.Search == nil:
		return "", fmt.Errorf("%s can't search, so it can't be used for searches.", backend.Title)
	case use == Pages && backend.Extract == nil:
		return "", fmt.Errorf("%s can't read pages, so it can't be used for pages.", backend.Title)
	}
	if plan != "" {
		tiers := map[string]any{}
		// Preserve existing provider tiers and any variable references.
		if held, ok := cfg.Written(webconfig.ProviderTier).(map[string]any); ok {
			tiers = maps.Clone(held)
		}
		delete(tiers, backend.Name)
		if plan != webconfig.Auto {
			tiers[backend.Name] = plan
		}
		writes[webconfig.ProviderTier] = tiers
	}
	chosen := func(key string) bool { return Chosen(cfg, key) == backend.Name }
	switch use {
	case Both:
		writes[webconfig.Backend], writes[webconfig.SearchBackend], writes[webconfig.ExtractBackend] = backend.Name, nil, nil
	case Searches:
		writes[webconfig.SearchBackend] = backend.Name
		if chosen(webconfig.Backend) {
			writes[webconfig.Backend] = nil
		}
		if chosen(webconfig.ExtractBackend) {
			writes[webconfig.ExtractBackend] = nil
		}
	case Pages:
		writes[webconfig.ExtractBackend] = backend.Name
		if chosen(webconfig.Backend) {
			writes[webconfig.Backend] = nil
		}
		if chosen(webconfig.SearchBackend) {
			writes[webconfig.SearchBackend] = nil
		}
	}
	if err := write(cfg, writes); err != nil {
		return "", err
	}
	if use == Unchanged {
		return backend.Title + " is now on the " + planLabel(plan) + ". " + r.InUse(cfg), nil
	}
	return r.InUse(cfg), nil
}

// planLabel returns a human-readable description of a provider tier.
func planLabel(plan string) string {
	switch plan {
	case webconfig.Free:
		return "free plan"
	case webconfig.Paid:
		return "paid plan"
	}
	return "automatic plan"
}

// write persists config updates in deterministic key order. Passing nil resets a key to its default.
func write(cfg *config.Config, writes map[string]any) error {
	keys := slices.Sorted(maps.Keys(writes))
	for _, key := range keys {
		if err := cfg.Set(key, writes[key]); err != nil {
			return fmt.Errorf("failed to save %s: %s", strings.TrimPrefix(key, webconfig.Key+"."), err)
		}
	}
	return nil
}
