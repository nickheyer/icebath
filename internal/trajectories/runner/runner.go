package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
)

type holding struct {
	trajectories *trajectories.Trajectories
}

// Register adds the trajectories background service to the runner host.
func Register(host *runner.Runner, tj *trajectories.Trajectories) {
	tj.Bind(host)
	host.Register(holding{trajectories: tj})
}

// Sources returns nil because compression jobs are not agent runs.
func (holding) Sources() []runner.Source {
	return nil
}

func (holding) Service() runner.Service {
	return runner.Service{Name: "trajectories", Title: "Trajectories", About: "Compresses trajectories to a token budget",
		Limit: trajectories.Stopping, Claims: true}
}

func (h holding) Start(ctx context.Context, host *runner.Runner) error {
	h.trajectories.Bind(host)
	return h.trajectories.Hold(ctx)
}

func (h holding) Stop(profile string) error {
	return h.trajectories.StopProfile(profile)
}

func (h holding) Holds(profile string) string {
	return h.trajectories.Holds(profile)
}
