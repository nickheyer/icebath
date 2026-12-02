package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/pause"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type watch struct {
	pause *pause.Pause
}

// Registers the watch of the emergency stop as a service of the runner host: what a stop put in force or lifted in another icebath of the
// settings folder comes to here within seconds
func Register(host *runner.Runner, ps *pause.Pause) {
	host.Register(watch{pause: ps})
}

// Runs started: none, watching the stops is no run
func (watch) Sources() []runner.Source {
	return nil
}

func (watch) Service() runner.Service {
	return runner.Service{Name: "pause", Title: "Emergency stop",
		About: "Acts here on a stop put in force or lifted in any icebath of this computer"}
}

func (w watch) Start(ctx context.Context, _ *runner.Runner) error {
	return w.pause.Watch(ctx)
}
