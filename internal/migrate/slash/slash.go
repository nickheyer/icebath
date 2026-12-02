package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	migrateserver "github.com/nickheyer/icebath/v2/internal/migrate/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *migrateserver.Verbs
}

func Register(host *slash.Slash, verbs *migrateserver.Verbs) {
	host.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: migrateserver.Command, Usage: migrateserver.Usage,
		Help: "Bring in the setup of another agent program, such as Claude Code, Codex or OpenClaw", Run: c.run}}
}

// Runs the words after /migrate on the profile of the session they were typed in: in a chat app only the list answers, since everything
// else reads the person's files and writes keys, which runs in a session of the terminal app at this computer. A usage error is the answer
// itself
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	here := call.Platform == "tui" || call.Platform == "cli"
	return slash.Answered(c.verbs.Run(ctx, call.Config, migrateserver.From{Here: here}, call.Argument))
}
