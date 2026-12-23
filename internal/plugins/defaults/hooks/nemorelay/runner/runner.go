package runner

import (
	"context"
	"time"

	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// look is the runtime health check interval, and limit is the shutdown timeout.
const (
	look  = 5 * time.Second
	limit = 20 * time.Second
)

type service struct {
	runtimes *runtimes.Runtimes
}

// Register registers the NeMo Relay runner service, ordered last so final turn scopes flush before shutdown.
func Register(registry *runner.Registry, rt *runtimes.Runtimes) {
	registry.Register(service{runtimes: rt})
}

func (service) Sources() []runner.Source {
	return nil
}

func (service) Service() runner.Service {
	return runner.Service{Name: nemorelayconfig.Service, Title: "NeMo Relay", About: "Manages NeMo Relay plugin runtimes for enabled profiles",
		Limit: limit, Last: true}
}

// Start polls runtimes until ctx cancels, stopping runtimes for disabled profiles and closing all runtimes on shutdown.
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

// Stop shuts down and evicts the NeMo Relay runtime host for profile before directory relocation or deletion.
func (s service) Stop(profile string) error {
	return s.runtimes.StopProfile(profile)
}
