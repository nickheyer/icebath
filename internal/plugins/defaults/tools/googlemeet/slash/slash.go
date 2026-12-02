package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/words"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	config *config.Config
	calls  *meet.Meet
}

func Register(registry *slash.Registry, cfg *config.Config, calls *meet.Meet) {
	registry.Register(commands{config: cfg, calls: calls})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "meet", Usage: strings.TrimPrefix(words.Usage, "/meet "),
		Help: "Have a bot join a Google Meet call, write down what is said, speak in it and leave", Run: c.run}}
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	return words.Run(ctx, c.calls, c.config.In(call.Config.Profile()), call.Argument, call.Platform, call.SessionID)
}
