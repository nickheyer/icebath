package slash

import (
	"context"
	"fmt"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// A command of an extension a project keeps, with the name of the extension it is of and the root of the project, which alone has it
type placedCommand struct {
	slash.Command
	extension, place string
}

// Commands of the extensions of projects of the profile in effect, the prompts their manifests ship whether or not their code runs yet and
// those their code registered once it runs, each of the sessions working in its project alone; and the same as one command of each name,
// which runs the one of the project the session works in, the nearest where projects nest, so projects whose extensions name a command
// alike each have theirs
func (c commands) placed(cfg *config.Config) (all []placedCommand, merged []slash.Command) {
	add := func(command slash.Command, e *extensions.Extension) {
		command.Folders = []string{e.Place}
		all = append(all, placedCommand{Command: command, extension: e.Name, place: e.Place})
	}
	for _, e := range c.host.PlacedOn(cfg) {
		for _, command := range e.Manifest.Commands {
			add(c.prompt(e, command), e)
		}
	}
	for _, guest := range c.host.Placed(cfg.Profile()) {
		for _, item := range extensions.Specs[protocolv1.Command](guest) {
			add(run(guest, item), guest.Extension())
		}
	}
	for _, command := range all {
		at := slices.IndexFunc(merged, func(m slash.Command) bool { return m.Name == command.Name })
		if at < 0 {
			merged = append(merged, slash.Command{Name: command.Name, Usage: command.Usage, Help: command.Help, Extra: true,
				Run: dispatch(command.Name, all)})
			at = len(merged) - 1
		}
		if !slices.Contains(merged[at].Folders, command.place) {
			merged[at].Folders = append(merged[at].Folders, command.place)
		}
		// Aliases a command of any of the projects takes are the merged one's, run as its name is
		for _, alias := range command.Aliases {
			if !slices.Contains(merged[at].Aliases, alias) {
				merged[at].Aliases = append(merged[at].Aliases, alias)
			}
		}
	}
	return all, merged
}

// The command of the name among those of projects the session at the folder works in, the nearest project's where they nest; nil for
// none
func nearest(name, folder string, all []placedCommand) *placedCommand {
	if folder == "" {
		return nil
	}
	cwd := fsx.Resolved(folder)
	var found *placedCommand
	for i := range all {
		p := &all[i]
		if p.Name == name && fsx.Within(cwd, p.place) && (found == nil || len(p.place) > len(found.place)) {
			found = p
		}
	}
	return found
}

// Runs the command of the name of the project the session works in, and refuses in words in a session of no project that has it, which a
// lookup by its name may still hand it to
func dispatch(name string, all []placedCommand) func(context.Context, *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		found := nearest(name, call.Cwd, all)
		if found == nil {
			return "", fmt.Errorf("There is no command /%s in this session: it is one of extensions that projects keep, and this session works in "+
				"none of those projects.", name)
		}
		return found.Run(ctx, call)
	}
}

// Roots of the projects of the profile whose extension of each name in effect stands in place of the profile's own of that name in their
// sessions
func (c commands) standIns(cfg *config.Config) map[string][]string {
	out := map[string][]string{}
	for _, e := range c.host.PlacedOn(cfg) {
		out[e.Name] = append(out[e.Name], e.Place)
	}
	return out
}

// A command of an extension of the profile as the sessions of projects have it: in one of a project whose extension of the same name stands
// in place of the profile's, that extension's command of the name runs, the nearest project's where projects nest, and a name it lacks is
// told absent; elsewhere the command runs as it is
func standing(command slash.Command, extension string, places []string, all []placedCommand) slash.Command {
	if len(places) == 0 {
		return command
	}
	inner, name := command.Run, command.Name
	command.Run = func(ctx context.Context, call *slash.Call) (string, error) {
		// The project nearest the session whose extension stands in place of the profile's
		place := ""
		if call.Cwd != "" {
			cwd := fsx.Resolved(call.Cwd)
			for _, root := range places {
				if fsx.Within(cwd, root) && len(root) > len(place) {
					place = root
				}
			}
		}
		if place == "" {
			return inner(ctx, call)
		}
		ours := func(p placedCommand) bool { return p.place == place && p.extension == extension && p.Name == name }
		if at := slices.IndexFunc(all, ours); at >= 0 {
			return all[at].Run(ctx, call)
		}
		return "", fmt.Errorf("There is no command /%s in this session: the extension %s of this project stands in place of yours, and it "+
			"has none of that name.", name, extension)
	}
	return command
}
