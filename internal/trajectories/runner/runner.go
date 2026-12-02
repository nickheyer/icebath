package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
)

type holding struct {
	trajectories *trajectories.Trajectories
}

// Registers the compressions of trajectories as a service of the runner host, which holds those going on while icebath runs and stops them
// as it stops
func Register(host *runner.Runner, tj *trajectories.Trajectories) {
	host.Register(holding{trajectories: tj})
}

// Runs started: none, a compression is no run of the agent
func (holding) Sources() []runner.Source {
	return nil
}

func (holding) Service() runner.Service {
	return runner.Service{Name: "trajectories", Title: "Trajectories", About: "Compresses trajectories to a token budget",
		Limit: trajectories.Stopping}
}

func (h holding) Start(ctx context.Context, _ *runner.Runner) error {
	return h.trajectories.Hold(ctx)
}
