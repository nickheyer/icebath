package loops

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/loops/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

type commands struct {
	loops *server.Loops
}

func registerSlash(registry *slash.Registry, loops *server.Loops) {
	registry.Register(commands{loops: loops})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "loop", Usage: "[interval] <prompt> [--times N] [--forever] [--later] [--until <condition>] | status | pause | resume | stop | " +
			"writable [<folder>... | clear] | help", Help: "Run a prompt repeatedly on this session", Run: c.loop},
		{Name: "heartbeat", Aliases: []string{"hb"}, Usage: "every <interval> <prompt> | status | pause | resume | stop | " +
			"writable [<folder>... | clear] | help", Help: "Run a prompt whenever this session sits idle", Run: c.heartbeat},
		{Name: "loops", UiAction: slash.OpenView("loops"), Help: "List the loops and heartbeats of every session in this profile", Run: c.list},
	}
}

func (c commands) list(ctx context.Context, call *slash.Call) (string, error) {
	return c.loops.Listing(ctx, call.Config)
}

func (c commands) loop(ctx context.Context, call *slash.Call) (string, error) {
	return c.loops.Loop(ctx, call.Config, call.SessionID, call.Argument)
}

func (c commands) heartbeat(ctx context.Context, call *slash.Call) (string, error) {
	return c.loops.Heartbeat(ctx, call.Config, call.SessionID, call.Argument)
}
