package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	connectorserver "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/connector/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

// commands provides /connector.
type commands struct {
	verbs *connectorserver.Verbs
}

// Register adds /connector to registry.
func Register(registry *slash.Registry, verbs *connectorserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: connectorserver.Command, Usage: "[status|link [app]|code <code>|unlink <app> <user ID>]",
		Help: "Link chat accounts to this agent through the relay connector", Run: c.run}}
}

// run executes a /connector command line for the session's profile.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, call.Config, call.Argument))
}
