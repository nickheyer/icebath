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
		Help: "Find, install and manage extensions, packs of them and the extensions of projects", Run: c.extensions}}
}

// Runs the words after /extensions on the profile of the session they were typed in, those about projects on the folder it works in. Words
// not understood answer with what they take, which the session shows as it is rather than under the mark of a refusal
func (c commands) extensions(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.verbs.Run(ctx, call.Config, call.Cwd, call.Argument))
}
