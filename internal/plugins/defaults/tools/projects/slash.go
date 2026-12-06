package projects

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *server.Verbs
}

func registerSlash(registry *slash.Registry, verbs *server.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "projects", Usage: "[list|show|create|switch|use|rename|describe|icon|add|remove|main|label|bind|unbind|archive|restore|" +
			"delete] ...", Help: "Named groups of folders this session can work in", Run: c.projects},
		{Name: "cd", Usage: "[folder]", Help: "Move this session to work in another folder", Run: c.cd},
	}
}

// Moves the session the words were typed in to another folder, or says the one it works in: typed anywhere but the terminal app or the
// command line of this computer, such as in a chat app, only into a folder inside that one or of a project
func (c commands) cd(ctx context.Context, call *slash.Call) (string, error) {
	local := call.Platform == "" || call.Platform == "tui" || call.Platform == "cli"
	answer, err := c.verbs.Cd(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Cwd: call.Cwd,
		Limited: call.Commands != nil, Chat: !local}, call.Argument)
	return slash.Answered(answer, err)
}

// Runs the words after /projects as the profile of the session they were typed in, as words typed in a session: a relative folder is read
// in the folder the session works in, a folder brought into a project lies inside it, and a person a chat app limits to some of its
// commands runs only the verbs that read. A usage error is the answer itself, so the session shows it as it is rather than under the mark
// of a refusal
func (c commands) projects(ctx context.Context, call *slash.Call) (string, error) {
	answer, err := c.verbs.Run(ctx, server.From{Profile: call.Config.Profile(), Session: call.SessionID, Cwd: call.Cwd,
		Limited: call.Commands != nil, Chat: true}, call.Argument)
	return slash.Answered(answer.Text, err)
}
