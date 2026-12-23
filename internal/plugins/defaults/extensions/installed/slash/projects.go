package slash

import (
	"context"
	"fmt"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// placedCommand associates a project-extension slash command with its extension and project root.
type placedCommand struct {
	slash.Command
	extension, place string
}

// placed returns all project-scoped extension slash commands and merged dispatchers that resolve the nearest matching project.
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
		// Merge aliases from all project definitions onto the dispatched command.
		for _, alias := range command.Aliases {
			if !slices.Contains(merged[at].Aliases, alias) {
				merged[at].Aliases = append(merged[at].Aliases, alias)
			}
		}
	}
	return all, merged
}

// nearest returns the matching project command for the deepest enclosing project root, or nil if none match.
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

// dispatch returns a command handler that runs the matching project command for the session's working directory.
func dispatch(name string, all []placedCommand) func(context.Context, *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		found := nearest(name, call.Cwd, all)
		if found == nil {
			return "", fmt.Errorf("Command /%s is unavailable in this session: it belongs to a project extension and this session is not inside any "+
				"matching project.", name)
		}
		return found.Run(ctx, call)
	}
}

// standIns returns project roots where a project extension overrides the profile extension of the same name.
func (c commands) standIns(cfg *config.Config) map[string][]string {
	out := map[string][]string{}
	for _, e := range c.host.PlacedOn(cfg) {
		out[e.Name] = append(out[e.Name], e.Place)
	}
	return out
}

// standing wraps a profile extension command so project overrides take precedence in matching project directories.
func standing(command slash.Command, extension string, places []string, all []placedCommand) slash.Command {
	if len(places) == 0 {
		return command
	}
	inner, name := command.Run, command.Name
	command.Run = func(ctx context.Context, call *slash.Call) (string, error) {
		// Find the deepest enclosing project root where this extension overrides the profile command.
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
		return "", fmt.Errorf("Command /%s is unavailable in this session: project extension %s overrides the profile extension and does not "+
			"define it.", name, extension)
	}
	return command
}
