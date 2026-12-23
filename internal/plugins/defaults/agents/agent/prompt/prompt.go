package prompt

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Assembles the agent's system prompt sections and manages session prompt caches.
type sections struct {
	prompt.Keeper
	probe *probes
	// Skill registry used to check whether icebath-agent is listed.
	skills *skills.Registry
	// Gateway platform registry supplying dynamic platform hints.
	apps *gateway.Registry
	// Tool registry providing read guards for project context files.
	guards *tools.Registry
}

// Cache key prefix for session-start workspace snapshots.
const workspaceKept = "workspace:"

// SessionStart reports whether name is a snapshot captured at session start that persists across prompt refreshes.
func SessionStart(name string) bool {
	return strings.HasPrefix(name, workspaceKept)
}

func Register(registry *prompt.Registry, keeper prompt.Keeper, skillset *skills.Registry, host *terminal.Terminal, apps *gateway.Registry,
	guards *tools.Registry) {
	registry.Register(sections{Keeper: keeper, probe: newProbes(host), skills: skillset, apps: apps, guards: guards})
	// Register the agent's prompt-injection hearer if keeper implements prompt.Hearer (heard.go).
	if hearer, ok := keeper.(prompt.Hearer); ok {
		registry.Register(hearing{Hearer: hearer})
	}
}

// InstructionFiles reports the project instruction filenames this registrant loads so Strict threat scanning protects them.
func (sections) InstructionFiles() []string {
	var out []string
	for _, group := range InstructionFiles {
		out = append(out, group...)
	}
	return out
}

func (s sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	help := helpGuidance
	if listed, err := s.skills.Listed(ctx, env, "icebath-agent"); err != nil {
		return nil, err
	} else if listed {
		help = helpSkillGuidance
	}
	out := []prompt.Section{
		{Tier: prompt.Identity, Name: "identity", Text: identity(ctx, env)},
		{Tier: prompt.Stable, Name: "help", Text: help},
	}
	out = append(out, guidance(env)...)
	coding := posture(ctx, env)
	out = append(out, prompt.Section{Tier: prompt.Stable, Name: "coding guidance", Text: coding.guidance})
	out = append(out, prompt.Section{Tier: prompt.Project, Name: "context files", Text: s.contextFiles(ctx, env)})
	// Place post-workspace sections in the Project tier when a workspace snapshot exists, otherwise Stable.
	tier := prompt.Stable
	if coding.workspace != "" {
		tier = prompt.Project
	}
	out = append(out,
		prompt.Section{Tier: prompt.Project, Name: "workspace", Text: coding.workspace},
		prompt.Section{Tier: tier, Name: "coding instructions", Text: coding.instructions},
		prompt.Section{Tier: tier, Name: "python toolchain", Text: s.probe.line(ctx, env)},
		prompt.Section{Tier: tier, Name: "platform hint", Text: PlatformHint(env, s.apps)},
		prompt.Section{Tier: prompt.Turn, Name: "active profile", Text: activeProfile(env)},
		prompt.Section{Tier: prompt.Turn, Name: "timestamp", Text: timestamp(env)},
	)
	return out, nil
}
