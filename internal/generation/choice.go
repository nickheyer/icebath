package generation

import (
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// State represents the readiness status of a generation service for a profile.
type State int

const (
	// InUse indicates the service is currently active for this media kind.
	InUse State = iota
	// Ready indicates the service is configured and available.
	Ready
	// Free indicates the service is ready and free to use.
	Free
	// NeedsKey indicates the service requires an API key.
	NeedsKey
	// NotConnected indicates the service requires a connected provider account.
	NotConnected
	// NeedsSetup indicates the service requires additional profile variables or extension setup.
	NeedsSetup
)

func (s State) String() string {
	switch s {
	case InUse:
		return "In use"
	case Ready:
		return "Ready"
	case Free:
		return "Free"
	case NeedsKey:
		return "Needs an API key"
	case NeedsSetup:
		return "Needs setup"
	}
	return "Not connected"
}

// On reports whether generation is enabled for kind.
func On(cfg *config.Config, kind Kind) bool {
	return kind != Video || cfg.GetBool(generationconfig.VideoEnabled)
}

// Standing summarizes available services and active selection for a media kind.
type Standing struct {
	// Services lists all registered services for the kind.
	Services []Service
	// Set reports whether each corresponding entry in Services is configured.
	Set  []bool
	kind Kind
	// on reports whether the kind is enabled; chosen is the configured provider name.
	on     bool
	chosen string
	// active is the index of the selected service in Services, or -1 if unavailable.
	active int
}

// Standing evaluates all services for kind against cfg and returns their current readiness.
func (r *Registry) Standing(cfg *config.Config, kind Kind) Standing {
	making := r.Making(cfg, kind)
	set := make([]bool, len(making))
	for i, service := range making {
		set[i] = service.Set(cfg)
	}
	chosen := Chosen(cfg, kind)
	return Standing{Services: making, Set: set, kind: kind, on: On(cfg, kind), chosen: chosen,
		active: pick(making, chosen, func(i int) bool { return set[i] })}
}

// pick returns the index of the chosen service, or the first configured service if none is chosen (or -1 if unavailable).
func pick(making []Service, chosen string, set func(i int) bool) int {
	for i, service := range making {
		if chosen != "" && service.Matches(chosen) || chosen == "" && set(i) {
			return i
		}
	}
	return -1
}

// Serving returns the name of the active, ready service for kind, or an empty string if none is usable.
func (s Standing) Serving() string {
	if !s.on || s.active < 0 || !s.Set[s.active] {
		return ""
	}
	return s.Services[s.active].Name
}

// State returns the readiness status of the service at index i.
func (s Standing) State(i int) State {
	service, set := s.Services[i], s.Set[i]
	switch {
	case s.Serving() == service.Name:
		return InUse
	case set && service.Setup.Badge == "free":
		return Free
	case set:
		return Ready
	case service.Setup.Key != "":
		return NeedsKey
	case len(service.Setup.Needs) > 0:
		return NeedsSetup
	}
	return NotConnected
}

// Hindrance returns an actionable message explaining why generation is unavailable, or an empty string if ready or disabled.
func (s Standing) Hindrance() string {
	if !s.on {
		return ""
	}
	noun := s.kind.noun()
	if s.active < 0 {
		if s.chosen != "" {
			return fmt.Sprintf("The selected %s service %s is not available. Pick one below.", s.kind, s.chosen)
		}
		return "No " + string(s.kind) + " service is ready yet. Pick one below."
	}
	service := s.Services[s.active]
	switch {
	case s.Set[s.active]:
		return ""
	case service.Setup.Key != "":
		return service.Title + " requires an API key to generate " + noun + "."
	case len(service.Setup.Needs) > 0:
		return service.Title + " requires additional configuration values before generating " + noun + "."
	}
	return service.Title + " requires a connected account to generate " + noun + "."
}

// Choose selects the named service for kind (or Automatic for "auto" or empty string).
func (r *Registry) Choose(cfg *config.Config, kind Kind, name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == generationconfig.Auto {
		return cfg.Set(kind.choice(), generationconfig.Auto)
	}
	if _, ok := r.Service(cfg, kind, name); !ok {
		return fmt.Errorf("Unknown %s service %q.", kind, name)
	}
	return cfg.Set(kind.choice(), name)
}

// SetVideos enables or disables video generation.
func SetVideos(cfg *config.Config, on bool) error {
	return cfg.Set(generationconfig.VideoEnabled, on)
}

// Note returns a status message describing the active service selection for kind.
func (r *Registry) Note(cfg *config.Config, kind Kind, name string) string {
	noun := strs.Capital(kind.noun())
	if name == "" {
		return noun + " will use the first ready service."
	}
	service, _ := r.Service(cfg, kind, name)
	switch {
	case !On(cfg, kind):
		return noun + " will use " + service.Title + " once videos are enabled."
	case !service.Set(cfg):
		return noun + " will use " + service.Title + " once it is ready."
	}
	return noun + " will use " + service.Title + "."
}

// noun returns the lowercase plural name for kind.
func (k Kind) noun() string {
	return strs.Plural(string(k))
}

// guard registers config write guards for provider selection and video enablement, preserving env var references.
func (r *Registry) guard(cfg *config.Config) {
	for _, kind := range []Kind{Image, Video} {
		cfg.Guard(kind.choice(), config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
			name, _ := value.(string)
			if !config.Referencing(name) {
				return true, r.Choose(cfg, kind, name)
			}
			used, _ := cfg.Expanded(name).(string)
			used = strings.ToLower(strings.TrimSpace(used))
			if _, ok := r.Service(cfg, kind, used); !ok && used != generationconfig.Auto {
				return true, fmt.Errorf("Unknown %s service %s.", kind, strings.TrimSpace(name))
			}
			return true, cfg.Set(key, name)
		}})
	}
	cfg.Guard(generationconfig.VideoEnabled, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		if text, ok := value.(string); ok && config.Referencing(text) {
			return true, cfg.Set(key, text)
		}
		on, ok := value.(bool)
		if !ok {
			return true, cfg.Set(key, nil)
		}
		return true, SetVideos(cfg, on)
	}})
}
