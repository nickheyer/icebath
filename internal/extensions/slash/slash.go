package slash

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	extensionsserver "github.com/nickheyer/icebath/v2/internal/extensions/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	verbs *extensionsserver.Verbs
}

func Register(registry *slash.Slash, verbs *extensionsserver.Verbs) {
	registry.Register(commands{verbs: verbs})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "extensions", Aliases: []string{"extension", "plugins"}, Usage: extensionsserver.Usage,
		Help: "Find, install, and manage extensions, extension packs, and project extensions", Run: c.extensions}}
}

// extensions dispatches /extensions commands against the session profile and working directory.
func (c commands) extensions(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(extensionsserver.FromSurface(ctx, call.Platform, call.Commands != nil), call.Config, call.Cwd, call.Argument))
}
