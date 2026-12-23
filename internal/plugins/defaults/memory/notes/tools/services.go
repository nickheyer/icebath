package tools

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// services exposes tools provided by active external memory services.
type services struct {
	memory *memory.Registry
	mu     sync.Mutex
	// Profiles with prepared sessions, used to list profile-specific memory services.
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

// Absent reports whether name, in any letter case, may be a tool, or with sets the toolset, of a memory service an extension offers cfg's
// profile: Tools lists those only once a session of the profile has prepared its tools, so until then such a name is no mistake.
func (s *services) Absent(cfg *config.Config, name string, sets bool) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	return slices.ContainsFunc(s.unlisted(cfg), func(def tools.Def) bool {
		return strings.EqualFold(def.Name, name) || sets && strings.EqualFold(memory.Toolset, name)
	})
}

// Asleep returns the toolset of the memory services an extension offers cfg's profile while Tools does not list them yet.
func (s *services) Asleep(cfg *config.Config) ([]string, bool) {
	if len(s.unlisted(cfg)) == 0 {
		return nil, false
	}
	return []string{memory.Toolset}, false
}

// unlisted returns the tools of the memory services extensions offer cfg's profile when no session of the profile has prepared its tools
// yet, so Tools does not list them.
func (s *services) unlisted(cfg *config.Config) []tools.Def {
	if cfg == nil {
		return nil
	}
	profile := cfg.Profile()
	s.mu.Lock()
	prepared := s.profiles[profile]
	s.mu.Unlock()
	if prepared {
		return nil
	}
	var defs []tools.Def
	for _, kind := range s.memory.Host().Registry.Live(profile) {
		defs = append(defs, kind.Tools...)
	}
	return defs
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

// defs wraps a memory kind's tools for a specific profile (or all profiles when empty).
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
				return "Requires " + kind.Title + " to be selected as the memory service."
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

// handle dispatches a memory service tool call to the profile's active service.
func (s *services) handle(host *memory.Memory, kind memory.Kind) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		if !slices.ContainsFunc(kind.Tools, func(def tools.Def) bool { return def.Name == call.Name }) {
			return tools.ErrorResult(errors.New("Unknown " + kind.Title + " tool: " + call.Name + "."))
		}
		if used, ok := host.Uses(call.Env.Config); !ok || used.Name != kind.Name {
			return tools.ErrorResult(errors.New(kind.Title + " is not the memory service for this profile."))
		}
		service, ok := host.Service(call.Env.Config)
		if !ok {
			return tools.ErrorResult(errors.New(kind.Title + " is unavailable, so the tool cannot run right now."))
		}
		handler, ok := service.(memory.Handler)
		if !ok {
			return tools.ErrorResult(errors.New(kind.Title + " does not handle tool calls, so " + call.Name + " cannot run."))
		}
		return handler.Handle(ctx, call)
	}
}

// Groups returns the tool group for external memory services.
func (*services) Groups() []tools.Group {
	return []tools.Group{{
		Title: memory.Group,
		Order: 115,
		Link: &tools.GroupLink{
			ConfigSection: memoryconfig.Key,
			Label:         "Memory",
			Guidance:      "Manage memory in /memory.",
			SlashCommand:  "memory",
		},
	}}
}
