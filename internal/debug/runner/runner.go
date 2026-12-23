package runner

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type tending struct {
	debug *debug.Debug
}

// Register registers the background debug paste cleanup service with runner.
func Register(host *runner.Runner, dg *debug.Debug) {
	host.Register(tending{debug: dg})
}

// Sources returns nil because paste cleanup does not spawn tracked runs.
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "debug", Title: "Debug reports", About: "Deletes expired shared debug reports"}
}

func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	return t.debug.Tend(ctx)
}
