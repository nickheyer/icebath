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
		Help: "Import settings and data from another agent application (e.g. Claude Code, Codex, OpenClaw)", Run: c.run}}
}

// run executes /migrate subcommands; mutating and file-reading subcommands require local tui or cli access.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	here := call.Platform == "tui" || call.Platform == "cli"
	return slash.Answered(c.verbs.Run(ctx, call.Config, migrateserver.From{Here: here}, call.Argument))
}
