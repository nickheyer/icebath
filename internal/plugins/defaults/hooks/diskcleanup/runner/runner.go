package runner

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// How often the schedules of the profiles are looked at
const look = time.Minute

type service struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
}

// The scheduled cleanup as a service of the runner host: each profile whose schedules this icebath holds cleaned once Clean every passed
// since its last scheduled run
func Register(registry *runner.Registry, cfg *config.Config, c *cleanup.Cleanup) {
	registry.Register(service{config: cfg, cleanup: c})
}

// Runs started: none, a cleanup is no run of the agent
func (service) Sources() []runner.Source {
	return nil
}

func (service) Service() runner.Service {
	return runner.Service{Name: "disk-cleanup", Title: "Disk cleanup", About: "Deletes the throwaway files the agent made once they are due",
		Claims: true}
}

func (s service) Start(ctx context.Context, host *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return look }, func(ctx context.Context) error {
		// A profile a stop of icebath holds is passed over, its cleanup due running once the stop is lifted
		for _, name := range host.Starting() {
			if ctx.Err() != nil {
				return nil
			}
			cfg := s.config.In(name)
			if !s.cleanup.Due(cfg) {
				continue
			}
			if _, err := s.cleanup.Run(ctx, cfg, cleanup.BySchedule); err != nil && !errors.Is(err, cleanup.ErrRunning) {
				log.Warn().Err(err).Str("profile", name).Msg("The scheduled disk cleanup of a profile failed")
			}
		}
		return nil
	})
}
