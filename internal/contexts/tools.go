package contexts

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Toolset is the toolset name for context-engine-provided model tools.
const Toolset = "context_engine"

// engineTools registers and dispatches tools exposed by static and live context engine kinds.
type engineTools struct {
	host *Contexts
	mu   sync.Mutex
	// profiles tracks initialized profiles with live engine tools included in Tools().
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

// Absent reports whether name, in any letter case, may be a tool, or with sets the toolset, of an engine an extension offers cfg's profile:
// Tools lists those only once a session of the profile has prepared its tools, so until then such a name is no mistake.
func (t *engineTools) Absent(cfg *config.Config, name string, sets bool) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	return slices.ContainsFunc(t.unlisted(cfg), func(def tools.Def) bool {
		return strings.EqualFold(def.Name, name) || sets && strings.EqualFold(Toolset, name)
	})
}

// Asleep returns the toolset of the engines an extension offers cfg's profile while Tools does not list them yet.
func (t *engineTools) Asleep(cfg *config.Config) ([]string, bool) {
	if len(t.unlisted(cfg)) == 0 {
		return nil, false
	}
	return []string{Toolset}, false
}

// unlisted returns the tools of the engines extensions offer cfg's profile when no session of the profile has prepared its tools yet, so
// Tools does not list them.
func (t *engineTools) unlisted(cfg *config.Config) []tools.Def {
	if cfg == nil {
		return nil
	}
	profile := cfg.Profile()
	t.mu.Lock()
	prepared := t.profiles[profile]
	t.mu.Unlock()
	if prepared {
		return nil
	}
	var defs []tools.Def
	for _, kind := range t.host.Live(profile) {
		defs = append(defs, kind.Tools...)
	}
	return defs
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

// defs wraps kind's tools with profile/engine gating and session routing.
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

// handle dispatches a tool call to the calling session's active context engine.
func (t *engineTools) handle(kind Kind) tools.Handler {
	return func(ctx context.Context, call *tools.Call) string {
		if !kind.offers(call.Name) {
			return tools.ErrorResult(fmt.Errorf("Unknown context engine tool: %s", call.Name))
		}
		engine := t.host.Engine(call.SessionID)
		if engine == nil || t.host.kindOf(call.SessionID) != kind.Name {
			return tools.ErrorResult(errors.New("This session's context engine does not provide this tool."))
		}
		handler, ok := engine.(Handler)
		if !ok {
			return tools.ErrorResult(fmt.Errorf("Unknown context engine tool: %s", call.Name))
		}
		return handler.Handle(ctx, call)
	}
}

// Groups returns the "Long sessions" tool group under the context config area.
func (t *engineTools) Groups() []tools.Group {
	return []tools.Group{{
		Title: "Long sessions",
		Order: 160,
		Link: &tools.GroupLink{
			ConfigSection: contextsconfig.Key,
			Label:         "Long sessions",
			Guidance:      "Manage long session settings in /settings context.",
			SlashCommand:  "settings context",
		},
	}}
}
