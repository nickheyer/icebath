package loops

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
)

type commands struct {
	loops *server.Loops
}

func registerSlash(registry *slash.Registry, loops *server.Loops) {
	registry.Register(commands{loops: loops})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "loop", Usage: "[interval] <prompt> [--times N] [--until <condition>] | status | pause | resume | stop | help",
			Help: "Wake this session up again and again with a prompt", Run: c.loop},
		{Name: "heartbeat", Usage: "every <interval> <prompt> | status | pause | resume | stop | help",
			Help: "Come back to this session with a prompt each time it sits idle", Run: c.heartbeat},
	}
}

func (c commands) loop(ctx context.Context, call *slash.Call) (string, error) {
	return c.loops.Loop(ctx, call.Config, call.SessionID, call.Argument)
}

func (c commands) heartbeat(ctx context.Context, call *slash.Call) (string, error) {
	return c.loops.Heartbeat(ctx, call.Config, call.SessionID, call.Argument)
}
