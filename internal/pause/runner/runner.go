package runner

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/pause"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type watch struct {
	pause *pause.Pause
}

// Register adds the stop-file watcher service to the runner host.
func Register(host *runner.Runner, ps *pause.Pause) {
	host.Register(watch{pause: ps})
}

// Sources returns nil because the watcher does not spawn tracked runs.
func (watch) Sources() []runner.Source {
	return nil
}

func (watch) Service() runner.Service {
	return runner.Service{Name: "pause", Title: "Emergency stop",
		About: "Syncs emergency stops started or lifted by other icebath processes"}
}

func (w watch) Start(ctx context.Context, _ *runner.Runner) error {
	return w.pause.Watch(ctx)
}
