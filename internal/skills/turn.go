package skills

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Turn constructs a Scope configured for a prompt turn's profile, working directory, platform, session, and offered tools.
func (r *Registry) Turn(env *prompt.Env) *Scope {
	s := r.Scope(env.Config, env.Cwd)
	s.Platform, s.Session = env.Platform, env.SessionID
	s.Tools, s.Toolsets = map[string]bool{}, map[string]bool{}
	toolsets := map[string]string{}
	if registry := r.shared().tools; registry != nil {
		for _, def := range registry.Tools() {
			toolsets[def.Name] = def.Toolset
		}
	}
	for _, name := range env.Tools {
		s.Tools[name] = true
		if toolset := toolsets[name]; toolset != "" {
			s.Toolsets[toolset] = true
		}
	}
	return s
}

// options builds IndexOptions from prompt turn settings.
func options(env *prompt.Env) IndexOptions {
	opts := IndexOptions{OneShot: env.OneShot}
	if env.Focus {
		opts.Demoted = map[string]bool{}
		for _, category := range NonCoding {
			opts.Demoted[category] = true
		}
	}
	return opts
}

// offering reports whether any skill tool is enabled in env.
func offering(env *prompt.Env) bool {
	return slices.ContainsFunc(Tools, env.Offers)
}

// Listed reports whether name appears in the turn's skill index and skill_view is offered.
func (r *Registry) Listed(ctx context.Context, env *prompt.Env, name string) (bool, error) {
	if !env.Offers(ViewTool) {
		return false, nil
	}
	index, err := r.IndexNaming(ctx, env, nil)
	if err != nil {
		return false, err
	}
	_, ok := listing(index)[name]
	return ok, nil
}

// Changes returns a skill-change note for the upcoming turn if available skills differ from system and prior user notes.
func (r *Registry) Changes(ctx context.Context, env *prompt.Env, system string, history []string) string {
	if !offering(env) {
		return ""
	}
	s := r.Turn(env)
	return s.Changes(ctx, system, options(env), history)
}
