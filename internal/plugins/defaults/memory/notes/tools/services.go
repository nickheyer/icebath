package tools

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The tools every kind of outside service brings, each offered while the profile uses its kind and handled by the service open for the
// calling session's profile, under the heading of memory: those of the fixed kinds, and those of the kinds each profile readied has of its
// own, such as one its extensions bring
type services struct {
	memory *memory.Registry
	mu     sync.Mutex
	// Profiles whose sessions readied their tools, whose own kinds' tools are listed
	profiles map[string]bool
}

func (s *services) Prepare(env *tools.Env) {
	if env == nil || env.Config == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.profiles[env.Config.Profile()] = true
}

func (s *services) Tools() []tools.Def {
	host := s.memory.Host()
	var defs []tools.Def
	for _, kind := range host.Kinds() {
		defs = append(defs, s.defs(host, kind, "")...)
	}
	s.mu.Lock()
	profiles := slices.Sorted(maps.Keys(s.profiles))
	s.mu.Unlock()
	for _, profile := range profiles {
		for _, kind := range host.Registry.Live(profile) {
			defs = append(defs, s.defs(host, kind, profile)...)
		}
	}
	return defs
}

// Tools of the kind, offered to the sessions of the profile given alone when one is
func (s *services) defs(host *memory.Memory, kind memory.Kind, profile string) []tools.Def {
	var defs []tools.Def
	for _, def := range kind.Tools {
		check, lacks := def.Check, def.Lacks
		def.Toolset, def.Group = memory.Toolset, memory.Group
		if profile != "" {
			def.Profile = profile
		}
		def.Check = func(env *tools.Env) bool {
			if profile != "" && env.Config.Profile() != profile {
				return false
			}
			used, ok := host.Uses(env.Config)
			return ok && used.Name == kind.Name && (check == nil || check(env))
		}
		def.Lacks = func(env *tools.Env) string {
			if kind.Lacks != nil {
				if why := kind.Lacks(host.Own(env.Config)); why != "" {
					return why
				}
			}
			if used, ok := host.Uses(env.Config); !ok || used.Name != kind.Name {
				return "It needs " + kind.Title + " picked as the memory service."
			}
			if lacks != nil {
				return lacks(env)
			}
			return ""
		}
		def.Handler = s.handle(host, kind)
		defs = append(defs, def)
	}
	return defs
}

// Hands a call of the kind's tool to the service open for the calling session's profile
func (s *services) handle(host *memory.Memory, kind memory.Kind) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		if !slices.ContainsFunc(kind.Tools, func(def tools.Def) bool { return def.Name == call.Name }) {
			return tools.ErrorResult(errors.New(kind.Title + " has no tool " + call.Name + "."))
		}
		if used, ok := host.Uses(call.Env.Config); !ok || used.Name != kind.Name {
			return tools.ErrorResult(errors.New(kind.Title + " is not the memory service of this profile."))
		}
		service, ok := host.Service(call.Env.Config)
		if !ok {
			return tools.ErrorResult(errors.New(kind.Title + " could not be opened, so the tool can't be used now."))
		}
		handler, ok := service.(memory.Handler)
		if !ok {
			return tools.ErrorResult(errors.New(kind.Title + " takes no tool calls, so " + call.Name + " can't be used."))
		}
		return handler.Handle(ctx, call)
	}
}

// The group of the tools of memory, whose options are the area of memory
func (*services) Groups() []tools.Group {
	return []tools.Group{{Title: memory.Group, Area: memoryconfig.Key, Order: 115}}
}
