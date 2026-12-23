package runner

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type keeper struct {
	graph *msgraph.Graph
}

// Register adds the Microsoft Graph subscription maintenance service to the runner.
func Register(host *runner.Runner, graph *msgraph.Graph) {
	// Only ownership controls subscription maintenance, not pauses: paused profiles keep renewing subscriptions
	// so Microsoft does not expire them and drop events generated during the pause.
	graph.Scheduling(host.Scheduling, host.Shifted)
	host.Register(keeper{graph: graph})
}

// Sources returns nil because the keeper does not dispatch agent runs.
func (keeper) Sources() []runner.Source {
	return nil
}

func (keeper) Service() runner.Service {
	return runner.Service{Name: "msgraph", Title: "Microsoft Graph",
		About: "Creates and renews the Microsoft Graph subscriptions that features request", Claims: true}
}

func (k keeper) Start(ctx context.Context, _ *runner.Runner) error {
	return k.graph.Watch(ctx)
}

func (k keeper) Stop(profile string) error {
	return k.graph.Stop(profile)
}

func (k keeper) Use(profile string) error {
	return k.graph.Use(profile)
}
