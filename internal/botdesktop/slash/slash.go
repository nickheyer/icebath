package slash

import (
	"context"
	"strings"

	botdesktopserver "github.com/lotekrelay/icebath/v2/internal/botdesktop/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/surface"
)

type commands struct {
	verbs *botdesktopserver.Verbs
}

// Register adds /desktop to registry. verbs are what DesktopService does, and the command runs every verb its usage names with them.
func Register(registry *slash.Registry, verbs *botdesktopserver.Verbs) {
	c := commands{verbs: verbs}
	registry.Register(slash.Commands{{
		Name:        botdesktopserver.Command,
		Usage:       botdesktopserver.Usage,
		Help:        "Start, stop or take over the agent desktop",
		Run:         c.run,
		Sessionless: true,
		ReadOnly:    true,
		UiAction:    slash.OpenView(botdesktopserver.Command),
	}})
}

// run answers /desktop for the profile an "@profile" prefix names, or for the caller's own profile, and asks a client with a desktop
// view to open it on the same argument.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	call.Open(slash.OpenView(botdesktopserver.Command).WithArgument(strings.TrimSpace(call.Argument)))
	return slash.Answered(c.verbs.Run(ctx, from(ctx, call), cfg, rest))
}

// from says who sent call: the window take and release act for, whether one of icebath's own clients on the server's computer sent it,
// and whether a chat app did. A chat app gets a screenshot as a file and, when it limits the sender's commands, sends status and shot
// alone.
func from(ctx context.Context, call *slash.Call) botdesktopserver.From {
	own := surface.IsOwn(call.Platform)
	sent := botdesktopserver.From{Own: own, Here: own && server.Here(ctx), Chat: !surface.IsNative(call.Platform),
		Limited: call.Commands != nil}
	if own {
		sent.Viewer = server.WindowID(ctx)
	}
	return sent
}
