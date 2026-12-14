package batch

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type runnerHost struct {
	batches *server.Batches
}

func (r runnerHost) Sources() []runner.Source {
	return r.batches.Sources()
}

func (r runnerHost) Service() runner.Service {
	return r.batches.Service()
}

func (r runnerHost) Start(ctx context.Context, host *runner.Runner) error {
	return r.batches.Start(ctx, host)
}

func (r runnerHost) TakeUp(ctx context.Context, cfg *config.Config, cut runner.Cut) runner.Taking {
	return r.batches.TakeUp(ctx, cfg, cut)
}

func (r runnerHost) Stop(profileName string) error {
	return r.batches.StopProfile(profileName)
}

type profileHost struct {
	batches *server.Batches
}

func (p profileHost) Delete(profileName string) error {
	return p.batches.StopProfile(profileName)
}

func (p profileHost) Stop(profileName string) error {
	return p.batches.StopProfile(profileName)
}

func (p profileHost) Holds(profileName string) string {
	return p.batches.Holds(profileName)
}

// registerRunner registers Batches as a runner source, background service, and profile stopper.
func registerRunner(registry *runner.Registry, batches *server.Batches) {
	registry.Register(runnerHost{batches: batches})
}

// registerProfile registers Batches as a profile holder and stopper so active batches block idle sleep and stop cleanly on profile move or delete.
func registerProfile(registry *profile.Registry, batches *server.Batches) {
	registry.Register(profileHost{batches: batches})
}
