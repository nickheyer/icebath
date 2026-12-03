package generation

import (
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a service stands for a profile, in the words every page and message says it in
type State int

const (
	// Makes things of the kind for the agent now
	InUse State = iota
	// Its key or account is there
	Ready
	// Ready, and costs nothing
	Free
	// Lacks the API key of its own it asks for
	NeedsKey
	// Lacks the account at a provider it uses
	NotConnected
	// Lacks variables of the profile it needs, such as those an extension asks for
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

// Whether the agent makes things of the kind at all: images always, videos only while Videos is on
func On(cfg *config.Config, kind Kind) bool {
	return kind != Video || cfg.GetBool(generationconfig.VideoEnabled)
}

// How the services of a kind stand for a profile, read once: the services that make it, each asked once whether it is set up, and the
// one Active picks among them
type Standing struct {
	// Services of the profile that make the kind, in their order
	Services []Service
	// Whether each service is set up, by its place in Services
	Set  []bool
	kind Kind
	// Whether the agent makes things of the kind at all, and the service the settings choose, empty for none
	on     bool
	chosen string
	// Place in Services of the service Active picks, -1 when the one chosen is not there or, with none chosen, none is set up
	active int
}

// How the services of the kind stand for the profile, every service of it listed and asked whether it is set up once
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

// Place in the list of the service that makes the kind with the settings: the one chosen, set up or not, else the first set up; -1 when
// the one chosen is not in the list or, with none chosen, none is set up
func pick(making []Service, chosen string, set func(i int) bool) int {
	for i, service := range making {
		if chosen != "" && service.Name == chosen || chosen == "" && set(i) {
			return i
		}
	}
	return -1
}

// Name of the service that makes things of the kind for the agent now, empty while none does: videos turned off, the service chosen not
// there or not ready, or none ready
func (s Standing) Serving() string {
	if !s.on || s.active < 0 || !s.Set[s.active] {
		return ""
	}
	return s.Services[s.active].Name
}

// How the service at the place in Services stands: in use while it makes things of the kind for the agent, else ready, free or what it
// lacks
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

// What keeps the agent from making things of the kind, a sentence; empty when nothing does or the person turned them off
func (s Standing) Hindrance() string {
	if !s.on {
		return ""
	}
	noun := s.kind.noun()
	if s.active < 0 {
		if s.chosen != "" {
			return fmt.Sprintf("Your settings name the %s service %s, which this icebath does not have. Pick one below.", s.kind, s.chosen)
		}
		return "The agent can't make " + noun + " until a service is ready. Pick one below."
	}
	service := s.Services[s.active]
	switch {
	case s.Set[s.active]:
		return ""
	case service.Setup.Key != "":
		return service.Title + " can't make " + noun + " until it has an API key."
	case len(service.Setup.Needs) > 0:
		return service.Title + " can't make " + noun + " until its extension has the values it asks for."
	}
	return service.Title + " can't make " + noun + " until its account is connected."
}

// Uses the service of the name for things of the kind, the model it has kept as it was; Automatic for auto, and for no name, which a
// reset of the setting writes. A name no service of the kind has is refused in a person's words
func (r *Registry) Choose(cfg *config.Config, kind Kind, name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" || name == generationconfig.Auto {
		return cfg.Set(kind.choice(), generationconfig.Auto)
	}
	if _, ok := r.Service(cfg, kind, name); !ok {
		return fmt.Errorf("No %s service is called %s.", kind, name)
	}
	return cfg.Set(kind.choice(), name)
}

// Turns the making of videos on or off, the one control of whether the agent makes them
func SetVideos(cfg *config.Config, on bool) error {
	return cfg.Set(generationconfig.VideoEnabled, on)
}

// What a choice of service says once it is kept, Automatic for no name
func (r *Registry) Note(cfg *config.Config, kind Kind, name string) string {
	noun := strs.Capital(kind.noun())
	if name == "" {
		return noun + " now come from the first service that is ready."
	}
	service, _ := r.Service(cfg, kind, name)
	switch {
	case !On(cfg, kind):
		return noun + " now come from " + service.Title + " once videos are on."
	case !service.Set(cfg):
		return noun + " now come from " + service.Title + " once it is ready."
	}
	return service.Title + " makes " + kind.noun() + " now."
}

// Plural of what the kind makes, lower case
func (k Kind) noun() string {
	return strs.Plural(string(k))
}

// Takes every write a person asks for of the choice of service and of the switch of videos through the functions the pages use. A value
// written as a reference to a variable is judged by what the variable gives and kept as it is written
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
				return true, fmt.Errorf("No %s service is called %s.", kind, strings.TrimSpace(name))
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
