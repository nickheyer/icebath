package slash

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	migrateserver "github.com/lotekrelay/icebath/v2/internal/migrate/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

type commands struct {
	verbs *migrateserver.Verbs
}

func Register(host *slash.Slash, verbs *migrateserver.Verbs) {
	host.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: migrateserver.Command, UiAction: slash.OpenView(migrateserver.Command), Usage: migrateserver.Usage,
		Help: "Import settings and data from another agent application (e.g. Claude Code, Codex, OpenClaw)", Run: c.run}}
}

// run executes /migrate subcommands. Writing settings and keys into a profile (a pasted export, an undo) needs one of icebath's own
// clients. Reading another app's files also needs one on the computer that runs icebath, connected for the whole settings folder
// (server.Here), as the first-run step reads that computer for the same callers alone.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	own := surface.IsOwn(call.Platform)
	return slash.Answered(c.verbs.Run(ctx, call.Config, migrateserver.From{Own: own, Here: own && server.Here(ctx)}, call.Argument))
}
