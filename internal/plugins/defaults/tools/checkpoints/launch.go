package checkpoints

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/launch"
)

// flags registers the --checkpoints CLI flag to enable checkpoints for the launched session only.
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
