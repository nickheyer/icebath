package runner

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// How often the service looks whether nothing has run long enough to give memory back
const every = time.Minute

type tending struct {
	contexts *contexts.Contexts
}

// Registers the giving back of memory once nothing has run for a while, as a service of the runner host
func Register(host *runner.Runner, cx *contexts.Contexts) {
	host.Register(tending{contexts: cx})
}

// Runs started: none, giving memory back is no run
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "memory-trim", Title: "Memory given back",
		About: "Gives the memory icebath no longer uses back to the system once nothing has run for a while"}
}

func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return every }, func(context.Context) error {
		t.contexts.Tidy()
		return nil
	})
}
