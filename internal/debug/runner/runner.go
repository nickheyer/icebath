package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/debug"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type tending struct {
	debug *debug.Debug
}

// Registers the work of the debug reports while icebath runs, the pastes whose time is up deleted, as a service of the runner host
func Register(host *runner.Runner, dg *debug.Debug) {
	host.Register(tending{debug: dg})
}

// Runs started: none, deleting pastes is no run
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "debug", Title: "Debug reports", About: "Deletes the shared debug reports whose time is up"}
}

func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	return t.debug.Tend(ctx)
}
