package slash

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
	packs *packs.Packs
}

func Register(registry *slash.Registry, verbs *server.Verbs, p *packs.Packs) {
	registry.Register(commands{verbs: verbs, packs: p})
}

// Qualified name of Impeccable's skill, which /impeccable loads
const impeccableSkill = packs.Impeccable + ":impeccable"

// /design and Hallmark's install commands always; /impeccable while Impeccable is on, its words as the skill's source gives them
func (c commands) Commands(cfg *config.Config) []slash.Command {
	out := []slash.Command{
		{Name: server.Command, Usage: "[status|on|off|engine ...]", Help: "See and switch the design skill packs", Run: c.run(server.Command)},
		{Name: server.Install, Usage: "[--dry-run] [--force] [--remove]", Help: "Switch Hallmark on after checking every theme and reference",
			Run: c.run(server.Install)},
		{Name: server.InstallHook, Usage: "[--global] [--print] [--remove]", Help: "Lint what the agent writes against Hallmark",
			Run: c.run(server.InstallHook)},
	}
	if cfg != nil && packs.On(cfg, packs.Impeccable) {
		if _, hint, err := payload.Usage(); err == nil {
			// Written as a usage of the tree, which completing the line reads: the groups the hint sets apart with middle dots one choice, so
			// every command is offered, and what a command acts on a hole, never a word to type
			usage := strings.NewReplacer(" · ", "|", "[target]", "[<target>]").Replace(hint)
			out = append(out, slash.Command{Name: packs.Impeccable, Usage: usage, Help: "Design, critique or polish an interface with Impeccable",
				Skill: true, Run: c.impeccable})
		}
	}
	return out
}

// Runs the words after one of the commands for the session's profile, Hallmark's lint acting on the folder it works in: a person a chat
// app limits to some of its commands only reads. A usage error is the answer itself
func (c commands) run(command string) func(ctx context.Context, call *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		if call.Config == nil {
			return "", errors.New("/" + command + " runs in a session, and this one has none.")
		}
		return slash.Answered(c.verbs.Line(ctx, server.From{Profile: call.Config.Profile(), Limited: call.Commands != nil, Cwd: call.Cwd},
			command+" "+call.Argument))
	}
}

// Sends Impeccable's skill to the model as the user's message with the command and its target, a word that stands for another written
// as that one, as every skill's command does
func (c commands) impeccable(ctx context.Context, call *slash.Call) (string, error) {
	if call.Config == nil {
		return "", errors.New("/impeccable runs in a session, and this one has none.")
	}
	if !packs.On(call.Config, packs.Impeccable) {
		return "", errors.New("Impeccable is off for this profile. /design on impeccable switches it on.")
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
		return "", errors.New("The skill " + impeccableSkill + " is off in this app, or in /skills.")
	}
	return "", host.Submit(ctx, call.SessionID, invocation.Message, strings.TrimSpace("/impeccable "+call.Argument))
}
