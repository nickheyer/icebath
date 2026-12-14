package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type keeper struct {
	graph *msgraph.Graph
}

// Register adds the Microsoft Graph subscription maintenance service to the runner.
func Register(host *runner.Runner, graph *msgraph.Graph) {
	graph.Scheduling(host.Starts, host.Shifted)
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
