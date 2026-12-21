package projects

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/surface"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "projects", UiAction: slash.OpenView("projects"), Usage: "[list|show|create|switch|use|rename|describe|icon|color|add|remove|main|label|bind|unbind|archive|restore|" +
			"delete] ...", Help: "Manage named project workspace groups", Run: c.projects},
		{Name: "cd", Usage: "[folder]", Help: "Change the working directory for this session", Run: c.cd},
	}
}

// cd changes or prints the session's working directory, restricting non-local surfaces to existing subdirectories or project folders.
func (c commands) cd(ctx context.Context, call *slash.Call) (string, error) {
	local := surface.IsLocal(call.Platform)
	answer, err := c.verbs.Cd(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Cwd: call.Cwd,
		Limited: call.Commands != nil, Chat: !local}, call.Argument)
	return slash.Answered(answer, err)
}

// projects runs /projects subcommands for the session profile, returning usage errors as plain command output.
func (c commands) projects(ctx context.Context, call *slash.Call) (string, error) {
	answer, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Cwd: call.Cwd,
		Limited: call.Commands != nil, Chat: true}, call.Argument)
	return slash.Answered(answer.Text, err)
}
