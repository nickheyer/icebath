package runner

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/msgraph"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type keeper struct {
	graph *msgraph.Graph
}

// Registers the keeper of the subscriptions of Microsoft Graph as a service of the runner host: what every feature subscribes to made,
// renewed before Graph ends it and made again when Graph removes it, while icebath runs
func Register(host *runner.Runner, graph *msgraph.Graph) {
	host.Register(keeper{graph: graph})
}

// Runs started: none, keeping subscriptions is no run
func (keeper) Sources() []runner.Source {
	return nil
}

func (keeper) Service() runner.Service {
	return runner.Service{Name: "msgraph", Title: "Microsoft Graph",
		About: "Keeps the subscriptions of Microsoft Graph made and renewed for every feature that asks for them"}
}

func (k keeper) Start(ctx context.Context, _ *runner.Runner) error {
	return k.graph.Watch(ctx)
}
