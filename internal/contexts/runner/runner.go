package runner

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// every is the polling interval for idle memory trimming.
const every = time.Minute

type tending struct {
	contexts *contexts.Contexts
}

// Register adds the idle memory-trim background service to host.
func Register(host *runner.Runner, cx *contexts.Contexts) {
	host.Register(tending{contexts: cx})
}

// Sources returns nil because memory trimming does not spawn runs.
func (tending) Sources() []runner.Source {
	return nil
}

func (tending) Service() runner.Service {
	return runner.Service{Name: "memory-trim", Title: "Memory trim",
		About: "Reclaims unused Go heap memory back to the OS when idle"}
}

func (t tending) Start(ctx context.Context, _ *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return every }, func(context.Context) error {
		t.contexts.Tidy()
		return nil
	})
}
