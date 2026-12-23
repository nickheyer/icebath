package prompt

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// System prompt instruction encouraging reusable skill creation
const guidance = "When you work out a non-trivial workflow, record it with skill_manage for future reuse."

// Registers prompt sections for skill guidance, auto-loaded or preloaded skills, and the skill index.
type sections struct {
	skills *skills.Registry
}

func Register(registry *prompt.Registry, skillset *skills.Registry) {
	registry.Register(sections{skills: skillset})
}

func (s sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	// A hosted agent works only in its own sandbox, so this computer's skill index, auto-loaded and preloaded skills stay out.
	if _, hosted := terminal.Hosted(env.Config); hosted {
		return nil, nil
	}
	var out []prompt.Section
	if env.Offers(skills.ManageTool) {
		out = append(out, prompt.Section{Tier: prompt.Stable, Name: "skills guidance", Text: guidance})
	}
	offered := slices.ContainsFunc(skills.Tools, env.Offers)
	if offered || len(env.Skills) > 0 {
		if err := s.skills.Turn(env).Seed(ctx); err != nil {
			return nil, err
		}
	}
	var loaded []string
	if offered && !env.IgnoreRules {
		text := env.Kept("skills auto load", func() string {
			text, names, missing := s.skills.Turn(env).AutoLoaded(ctx)
			loaded = names
			if len(missing) > 0 {
				env.Notify("Skipped missing or disabled preloaded skills: " + strings.Join(missing, ", ") + ".")
			}
			return text
		})
		out = append(out, prompt.Section{Tier: prompt.Stable, Name: "auto-loaded skills", Text: text})
	}
	if len(env.Skills) > 0 && !env.IgnoreRules {
		text := env.Kept("skills preload", func() string {
			already := map[string]bool{}
			for _, name := range loaded {
				already[name] = true
			}
			text, names, missing := s.skills.Turn(env).Preload(ctx, env.Skills, already)
			switch {
			case len(missing) > 0 && len(names) == 0:
				env.Notify("No skills were loaded because " + skills.Missing(missing) + ".")
			case len(missing) > 0:
				env.Notify("Skipped some skills because " + skills.Missing(missing) + ". Loaded: " + strings.Join(names, ", ") + ". Manage skills with /skills.")
			}
			return text
		})
		out = append(out, prompt.Section{Tier: prompt.Project, Name: "preloaded skills", Text: text})
	}
	index, err := s.skills.IndexNaming(ctx, env, s.skills.Basic(env.Config, env.Tools))
	if err != nil {
		return nil, err
	}
	return append(out, prompt.Section{Tier: prompt.Kept, Name: "skills", Text: index}), nil
}

// Inventory adds the skills a session can load, grouped by category, to the session inventory. A hosted agent's skills live in its
// sandbox, so this computer's skills stay out of its inventory as they stay out of its prompt.
func (s sections) Inventory(ctx context.Context, env *prompt.Env, into *prompt.Inventory) error {
	if _, hosted := terminal.Hosted(env.Config); hosted {
		return nil
	}
	groups, err := s.skills.Inventory(ctx, env)
	if err != nil {
		return err
	}
	into.Skills = prompt.Grouped(groups)
	return nil
}
