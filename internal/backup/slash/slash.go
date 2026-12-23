package slash

import (
	"context"

	backupserver "github.com/lotekrelay/icebath/v2/internal/backup/server"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

type commands struct {
	verbs *backupserver.Verbs
}

func Register(host *slash.Slash, verbs *backupserver.Verbs) {
	host.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: backupserver.Command, Aliases: []string{"backups"}, Usage: "[list|create|contents|verify|restore|import|remove|prune|check|mend ...]",
			Help: "Back up and restore profiles with signed archives", Run: c.run(backupserver.Command),
			UiAction: slash.OpenView(backupserver.Command)},
		{Name: backupserver.SnapshotCommand, Aliases: []string{"snap", "snapshots"}, UiAction: slash.OpenView(backupserver.SnapshotCommand),
			Usage: "[list|create [label]|restore <id> [--as name] [--trust]|prune [N]|remove <id>]",
			Help:  "Create and restore quick snapshots of settings, sessions, and keys", Run: c.run(backupserver.SnapshotCommand)},
	}
}

// run dispatches /backup and /snapshot commands with caller permissions. Restoring, removing, pruning, mending and writing an archive to
// a chosen path need one of icebath's own clients, never a chat app, and a connection held to one profile uses none of it, as
// BackupService refuses such a connection.
func (c commands) run(command string) func(ctx context.Context, call *slash.Call) (string, error) {
	return func(ctx context.Context, call *slash.Call) (string, error) {
		_, scoped := server.Scoped(ctx)
		from := backupserver.From{Limited: call.Commands != nil, Here: surface.IsOwn(call.Platform), Scoped: scoped}
		return slash.Answered(c.verbs.Run(ctx, from, command, call.Argument))
	}
}
