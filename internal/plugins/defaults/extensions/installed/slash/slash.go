// Slash commands of the extensions of a profile: the prompts their manifests ship, sent to the agent, and the commands their code registers
package slash

import (
	"cmp"
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Kind of the commands of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.Command{})

type commands struct {
	host *extensions.Extensions
	// What takes the prompt of a command into its session as the user's next message
	sessions *skills.Registry
}

func Register(registry *slash.Registry, kinds *extensions.Registry, sessions *skills.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "command", Spec: &protocolv1.Command{}, Slash: true, Project: true}}})
	registry.Register(commands{host: kinds.Host(), sessions: sessions})
}

// Commands of the extensions of the profile, those whose code runs started first, then those of the extensions of projects that run, each
// of the sessions working in its project alone. In the sessions of a project whose extension stands in place of the profile's of its
// name, the profile's commands of that extension run the project's of their names, and those it lacks are told absent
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
	// One of a name another command holds is left out where the registry lists them, and the profile's command of its extension runs it in
	// the sessions where that extension stands in place of the profile's
	return append(out, merged...)
}

// Command that sends the agent a prompt the manifest ships, what follows the command put where the prompt says $ARGUMENTS, otherwise after
// it
func (c commands) prompt(e *extensions.Extension, command extensions.PromptCommand) slash.Command {
	return slash.Command{Name: command.Name, Usage: "[what to add]", Help: cmp.Or(command.About, "Send the agent a prompt from "+e.Title()),
		Extra: true, Run: func(ctx context.Context, call *slash.Call) (string, error) {
			text := strings.ReplaceAll(command.Prompt, "$ARGUMENTS", call.Argument)
			if !strings.Contains(command.Prompt, "$ARGUMENTS") && strings.TrimSpace(call.Argument) != "" {
				text += "\n\n" + call.Argument
			}
			return "", c.sessions.Submit(ctx, call.SessionID, text, strings.TrimSpace("/"+command.Name+" "+call.Argument))
		}}
}

// Command the code of an extension runs, in the folder the session works in
func run(guest *extensions.Guest, item extensions.Item[*protocolv1.Command]) slash.Command {
	spec := item.Spec
	return slash.Command{Name: cmp.Or(spec.GetName(), item.Key), Aliases: spec.GetAliases(), Usage: spec.GetUsage(),
		Help: cmp.Or(spec.GetHelp(), "Run a command from "+guest.Extension().Title()), Extra: true,
		Run: func(ctx context.Context, call *slash.Call) (string, error) {
			var text protocolv1.Text
			err := guest.Call(ctx, kind, item.Key, &protocolv1.CommandRun{Argument: call.Argument, Session: call.SessionID, Cwd: call.Cwd}, &text, 0)
			return text.GetText(), err
		}}
}
