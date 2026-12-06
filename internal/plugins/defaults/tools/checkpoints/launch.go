package checkpoints

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/launch"
)

// Snapshots on for every session of a launch, whatever the profile's settings say. The agent's launch carries the flag to each session it
// starts as a setting of that session alone, so no other session, window or profile is touched
type flags struct{}

func registerLaunch(registry *launch.Registry) {
	registry.Register(flags{})
}

func (flags) Flags() []launch.Flag {
	return []launch.Flag{{Names: []string{"--checkpoints"}, Help: "Save file checkpoints before risky changes, restored with /rollback"}}
}

func (flags) Around(ctx context.Context, _ *connect.Client, _ launch.Given, run launch.Run) error {
	return run(ctx)
}
