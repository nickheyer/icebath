package contexts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Toolset of the tools context engines give the model
const Toolset = "context_engine"

// Tools of every engine kind, each offered while the profile's engine is its kind and handled by the engine of the calling session: those
// of the fixed kinds, and those of the kinds each profile readied has of its own, such as one its extensions bring
type engineTools struct {
	host *Contexts
	mu   sync.Mutex
	// Profiles whose sessions readied their tools, whose own kinds' tools are listed
	profiles map[string]bool
}

func (t *engineTools) Prepare(env *tools.Env) {
	if env == nil || env.Config == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.profiles[env.Config.Profile()] = true
}

func (t *engineTools) Tools() []tools.Def {
	var defs []tools.Def
	for _, kind := range t.host.Kinds() {
		defs = append(defs, t.defs(kind, "")...)
	}
	t.mu.Lock()
	profiles := slices.Sorted(maps.Keys(t.profiles))
	t.mu.Unlock()
	for _, profile := range profiles {
		for _, kind := range t.host.Live(profile) {
			defs = append(defs, t.defs(kind, profile)...)
		}
	}
	return defs
}

// Tools of the kind, offered to the sessions of the profile given alone when one is
func (t *engineTools) defs(kind Kind, profile string) []tools.Def {
	var defs []tools.Def
	for _, def := range kind.Tools {
		check, name := def.Check, kind.Name
		def.Toolset = Toolset
		def.Group = cmp.Or(def.Group, "Long sessions")
		if profile != "" {
			def.Profile = profile
		}
		def.Check = func(env *tools.Env) bool {
			if profile != "" && env.Config.Profile() != profile {
				return false
			}
			selected, _ := t.host.Selected(env.Config)
			return selected.Name == name && env.Config.GetString(contextsconfig.Engine) != "" && (check == nil || check(env))
		}
		def.Handler = t.handle(kind)
		defs = append(defs, def)
	}
	return defs
}

// Hands a call of the kind's tool to the calling session's engine
func (t *engineTools) handle(kind Kind) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		if !kind.offers(call.Name) {
			return tools.ErrorResult(fmt.Errorf("Unknown context engine tool: %s", call.Name))
		}
		engine := t.host.Engine(call.SessionID)
		if engine == nil || t.host.kindOf(call.SessionID) != kind.Name {
			return tools.ErrorResult(errors.New("No context engine of this kind runs this session, so the tool can't be used here."))
		}
		handler, ok := engine.(Handler)
		if !ok {
			return tools.ErrorResult(fmt.Errorf("Unknown context engine tool: %s", call.Name))
		}
		return handler.Handle(ctx, call)
	}
}

// The group of the tools of the engines of long sessions, whose options are the area of long sessions
func (t *engineTools) Groups() []tools.Group {
	return []tools.Group{{Title: "Long sessions", Area: contextsconfig.Key, Order: 160}}
}
