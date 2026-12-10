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

// look is how often profile cleanup schedules are checked.
const look = time.Minute

type service struct {
	config  *config.Config
	cleanup *cleanup.Cleanup
}

// Register registers the scheduled disk-cleanup runner service.
func Register(registry *runner.Registry, cfg *config.Config, c *cleanup.Cleanup) {
	registry.Register(service{config: cfg, cleanup: c})
}

// Sources returns nil because cleanup does not schedule agent runs.
func (service) Sources() []runner.Source {
	return nil
}

func (service) Service() runner.Service {
	return runner.Service{Name: "disk-cleanup", Title: "Disk cleanup", About: "Deletes expired agent-created temporary files on schedule",
		Claims: true}
}

func (s service) Start(ctx context.Context, host *runner.Runner) error {
	return runner.Every(ctx, func() time.Duration { return look }, func(ctx context.Context) error {
		// Skip paused profiles; their due cleanup runs once unpaused.
		for _, name := range host.Starting() {
			if ctx.Err() != nil {
				return nil
			}
			cfg := s.config.In(name)
			if !s.cleanup.Due(cfg) {
				continue
			}
			if _, err := s.cleanup.Run(ctx, cfg, cleanup.BySchedule); err != nil && !errors.Is(err, cleanup.ErrRunning) {
				log.Warn().Err(err).Str("profile", name).Msg("Scheduled disk cleanup failed")
			}
		}
		return nil
	})
}
