package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
	packs *packs.Packs
}

func Register(registry *slash.Registry, verbs *server.Verbs, p *packs.Packs) {
	registry.Register(commands{verbs: verbs, packs: p})
}

// Qualified skill name loaded by /impeccable.
const impeccableSkill = packs.Impeccable + ":impeccable"

// Commands registers /design, Hallmark install commands, and /impeccable when Impeccable is enabled.
func (c commands) Commands(cfg *config.Config) []slash.Command {
	out := []slash.Command{
		{Name: server.Command, UiAction: slash.OpenView(server.Command), Usage: "[status | on <pack> | off <pack> | engine [install]]",
			Help: "Show and turn on or off the design skill packs", Run: c.run(server.Command)},
		{Name: server.Install, Usage: "[--dry-run] [--force] [--remove]", Help: "Enable Hallmark after validating themes and references",
			Run: c.run(server.Install)},
		{Name: server.InstallHook, Usage: "[--global] [--print] [--remove]", Help: "Lint agent-written files against Hallmark rules",
			Run: c.run(server.InstallHook)},
	}
	if cfg != nil && packs.On(cfg, packs.Impeccable) {
		if _, hint, err := c.packs.Usage(cfg); err == nil {
			// Convert category separators and placeholders into slash-completion syntax.
			usage := strings.NewReplacer(" · ", "|", "[target]", "[<target>]").Replace(hint)
			out = append(out, slash.Command{Name: packs.Impeccable, Usage: usage, Help: "Design, critique, or polish an interface with Impeccable",
				Skill: true, Run: c.impeccable})
		}
	}
	return out
}

// run wraps a Verbs command, restricting mutations for limited chat callers.
func (c commands) run(command string) func(ctx context.Context, call *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		if call.Config == nil {
			return "", errors.New("/" + command + " requires an active session.")
		}
		return slash.Answered(c.verbs.Line(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil, Cwd: call.Cwd},
			command+" "+call.Argument))
	}
}

// impeccable invokes the Impeccable skill with alias resolution.
func (c commands) impeccable(ctx context.Context, call *slash.Call) (string, error) {
	if call.Config == nil {
		return "", errors.New("/impeccable requires an active session.")
	}
	if !packs.On(call.Config, packs.Impeccable) {
		return "", errors.New("Impeccable is disabled for this profile. Enable it with /design on impeccable.")
	}
	host := c.packs.Skills()
	scope := host.Scope(call.Config, call.Cwd)
	scope.Session, scope.Platform = call.SessionID, call.Platform
	if err := scope.Seed(ctx); err != nil {
		return "", err
	}
	request := payload.Route(call.Argument)
	invocation, ok, err := scope.Invoke(ctx, strings.TrimSpace("/"+impeccableSkill+" "+request), nil)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errors.New("Skill " + impeccableSkill + " is turned off. /skills enable " + impeccableSkill + " turns it on, adding --here " +
			"when it is off only in this app.")
	}
	return "", host.Submit(ctx, call.SessionID, invocation.Message, strings.TrimSpace("/impeccable "+call.Argument))
}
