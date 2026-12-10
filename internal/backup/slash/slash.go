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
			Help: "Back up and restore profiles with signed archives", Run: c.run(backupserver.Command)},
		{Name: backupserver.SnapshotCommand, Aliases: []string{"snap"}, Usage: "[list|create [label]|restore <id>|prune [N]|remove <id>]",
			Help: "Create and restore quick snapshots of settings, sessions, and keys", Run: c.run(backupserver.SnapshotCommand)},
	}
}

// run dispatches /backup and /snapshot commands with caller permissions.
func (c commands) run(command string) func(ctx context.Context, call *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		here := call.Platform == "tui" || call.Platform == "cli"
		return slash.Answered(c.verbs.Run(ctx, backupserver.From{Limited: call.Commands != nil, Here: here}, command, call.Argument))
	}
}
