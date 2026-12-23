package skills

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Inventory groups the skills a session on env's profile, folder and platform can load by category, as the system prompt's skill
// index lists them: visible, loadable and not turned off, with a project skill shadowing a profile skill of the same name, and skills
// that extensions provide under "plugin". It does not depend on which skill tools the session offers, so the session's inventory
// shows what the profile has.
func (r *Registry) Inventory(ctx context.Context, env *prompt.Env) (map[string][]string, error) {
	s := r.Turn(env)
	if err := s.Seed(ctx); err != nil {
		return nil, err
	}
	disabled := s.Disabled()
	entries, _ := s.indexEntries(s.indexFiles(), disabled)
	groups := map[string][]string{}
	listed := map[string]bool{}
	for _, e := range entries {
		if !e.Visible || e.Status == Shadowed || disabled[e.Name] || e.Load == "" || disabled[e.Load] || listed[e.Load] {
			continue
		}
		listed[e.Load] = true
		category := cmp.Or(e.Category, "general")
		groups[category] = append(groups[category], e.Load)
	}
	for _, provided := range s.pluginRows(disabled) {
		if !listed[provided.name] {
			listed[provided.name] = true
			groups["plugin"] = append(groups["plugin"], provided.name)
		}
	}
	return groups, nil
}
