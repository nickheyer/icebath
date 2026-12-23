// Package slash registers slash commands from profile extensions (manifest prompt templates and extension-implemented handlers).
package slash

import (
	"cmp"
	"context"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// kind is the extension protocol identifier for slash commands.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.Command{}) })

type commands struct {
	host *extensions.Extensions
	// sessions submits prompt-command text as a user message in the active session.
	sessions *skills.Registry
}

func Register(registry *slash.Registry, kinds *extensions.Registry, sessions *skills.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "command", Spec: &protocolv1.Command{}, Slash: true, Project: true}}})
	registry.Register(commands{host: kinds.Host(), sessions: sessions})
}

// Commands returns slash commands from enabled profile extensions and project extensions.
func (c commands) Commands(cfg *config.Config) []slash.Command {
	all, merged := c.placed(cfg)
	standIns := c.standIns(cfg)
	var out []slash.Command
	for _, e := range c.host.Active(cfg) {
		for _, command := range e.Manifest.Commands {
			out = append(out, standing(c.prompt(e, command), e.Name, standIns[e.Name], all))
		}
	}
	for _, guest := range c.host.Guests(cfg) {
		for _, item := range extensions.Specs[protocolv1.Command](guest) {
			out = append(out, standing(run(guest, item), guest.Extension().Name, standIns[guest.Extension().Name], all))
		}
	}
	// Duplicate command names are deduplicated by the registry, and profile commands handle project overrides via standing.
	return append(out, merged...)
}

// prompt builds a slash command that submits a manifest prompt template with $ARGUMENTS expansion.
func (c commands) prompt(e *extensions.Extension, command extensions.PromptCommand) slash.Command {
	return slash.Command{Name: command.Name, Usage: "[arguments]", Help: cmp.Or(command.About, "Send the agent a prompt from "+e.Title()),
		Extra: true, Run: func(ctx context.Context, call *slash.Call) (string, error) {
			text := strings.ReplaceAll(command.Prompt, "$ARGUMENTS", call.Argument)
			if !strings.Contains(command.Prompt, "$ARGUMENTS") && strings.TrimSpace(call.Argument) != "" {
				text += "\n\n" + call.Argument
			}
			return "", c.sessions.Submit(ctx, call.SessionID, text, strings.TrimSpace("/"+command.Name+" "+call.Argument))
		}}
}

// run builds a slash command backed by an extension RPC handler.
func run(guest *extensions.Guest, item extensions.Item[*protocolv1.Command]) slash.Command {
	spec := item.Spec
	return slash.Command{Name: cmp.Or(spec.GetName(), item.Key), Aliases: spec.GetAliases(), Usage: spec.GetUsage(),
		Help: cmp.Or(spec.GetHelp(), "Run a command from "+guest.Extension().Title()), Extra: true,
		Run: func(ctx context.Context, call *slash.Call) (string, error) {
			var text protocolv1.Text
			err := guest.Call(extensions.ForSession(ctx, call.SessionID), kind(), item.Key, &protocolv1.CommandRun{Argument: call.Argument, Session: call.SessionID, Cwd: call.Cwd}, &text, 0)
			return text.GetText(), err
		}}
}
