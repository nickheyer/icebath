package prompt

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// The agent's sections of the system prompt: who it is and how it works, the project it works in, and the moment the prompt is built;
// with the agent, handed in, as what keeps the prompts of sessions
type sections struct {
	prompt.Keeper
	probe *probes
	// Skills of the profiles, whose icebath-agent skill the help guidance points at when the turn lists it
	skills *skills.Registry
	// Chat apps of the profiles, each of which says what the agent is told of writing there
	apps *gateway.Registry
	// Guards of the tools, which refuse the prompt a context file they refuse a file tool's read of
	guards *tools.Registry
}

// Name the workspace snapshot of a session's folder is kept under, before the folder
const workspaceKept = "workspace:"

// Whether text a session keeps under the name was taken at the session's start and stays through a refresh of its prompt: the workspace
// snapshot
func SessionStart(name string) bool {
	return strings.HasPrefix(name, workspaceKept)
}

func Register(registry *prompt.Registry, keeper prompt.Keeper, skillset *skills.Registry, host *terminal.Terminal, apps *gateway.Registry,
	guards *tools.Registry) {
	registry.Register(sections{Keeper: keeper, probe: newProbes(host), skills: skillset, apps: apps, guards: guards})
	// The keeper of the prompts, the agent, tells each session what the scanner found in what it read (heard.go)
	if hearer, ok := keeper.(prompt.Hearer); ok {
		registry.Register(hearing{Hearer: hearer})
	}
}

func (s sections) Sections(ctx context.Context, env *prompt.Env) ([]prompt.Section, error) {
	help := helpGuidance
	if listed, err := s.skills.Listed(ctx, env, "icebath-agent"); err != nil {
		return nil, err
	} else if listed {
		help = helpSkillGuidance
	}
	out := []prompt.Section{
		{Tier: prompt.Stable, Name: "identity", Text: identity(ctx, env)},
		{Tier: prompt.Stable, Name: "help", Text: help},
	}
	out = append(out, guidance(env)...)
	coding := posture(ctx, env)
	out = append(out, prompt.Section{Tier: prompt.Stable, Name: "coding guidance", Text: coding.guidance})
	out = append(out, prompt.Section{Tier: prompt.Project, Name: "context files", Text: s.contextFiles(ctx, env)})
	// What follows the workspace snapshot goes with it in the project tier, or after the guidance when there is none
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
