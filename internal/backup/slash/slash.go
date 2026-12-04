package slash

import (
	"context"

	backupserver "github.com/nickheyer/icebath/v2/internal/backup/server"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *backupserver.Verbs
}

func Register(host *slash.Slash, verbs *backupserver.Verbs) {
	host.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: backupserver.Command, Usage: "[list|create|contents|verify|restore|import|remove|prune|check|mend ...]",
			Help: "Back up every profile into signed archives and restore them", Run: c.run(backupserver.Command)},
		{Name: backupserver.SnapshotCommand, Aliases: []string{"snap"}, Usage: "[list|create [label]|restore <id>|prune [N]|remove <id>]",
			Help: "Quick snapshots of settings, sessions and keys", Run: c.run(backupserver.SnapshotCommand)},
	}
}

// Runs the words after the command as words typed in a session, for who typed them where: a person a chat app limits only reads, and what writes
// over what icebath keeps runs only in a session of the terminal app at this computer. A usage error is the answer itself
func (c commands) run(command string) func(ctx context.Context, call *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		here := call.Platform == "tui" || call.Platform == "cli"
		return slash.Answered(c.verbs.Run(ctx, backupserver.From{Limited: call.Commands != nil, Here: here}, command, call.Argument))
	}
}
