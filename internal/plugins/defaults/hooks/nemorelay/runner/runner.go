package runner

import (
	"context"
	"time"

	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// How often the service looks at the runtimes, and the longest it takes to stop them all
const (
	look  = 5 * time.Second
	limit = 20 * time.Second
)

type service struct {
	runtimes *runtimes.Runtimes
}

// The runtimes are kept by a service of this icebath, which stops after the runs so what their turns ended with is recorded too, and ends
// every runtime as icebath ends
func Register(registry *runner.Registry, rt *runtimes.Runtimes) {
	registry.Register(service{runtimes: rt})
}

func (service) Sources() []runner.Source {
	return nil
}

func (service) Service() runner.Service {
	return runner.Service{Name: nemorelayconfig.Service, Title: "NeMo Relay", About: "Runs the NeMo Relay plugins of the profiles that turned them on",
		Limit: limit, Last: true}
}

// Looks at the runtimes every few seconds until the context ends, stopping the runtime of a profile that turned Relay off. Then ends every
// runtime: its sessions' scopes closed, its plugins flushed and closed
func (s service) Start(ctx context.Context, _ *runner.Runner) error {
	err := runner.Every(ctx, func() time.Duration { return look }, func(ctx context.Context) error {
		s.runtimes.Tend(ctx)
		return nil
	})
	if ctx.Err() == nil {
		return err
	}
	ending, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit-time.Second)
	defer cancel()
	s.runtimes.Close(ending)
	return nil
}
