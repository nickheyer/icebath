package checkpoints

import (
	"context"
	"os"
	"path/filepath"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// registerSessions prunes old checkpoints on server startup and forgets session state on release.
func registerSessions(registry *sessions.Registry, cfg *config.Config, forget func(session string)) {
	registry.OnStart(func(context.Context) { prune(cfg) })
	registry.OnRelease(func(_ context.Context, session string) { forget(session) })
}

// prune runs automatic checkpoint cleanup across all valid profiles.
func prune(cfg *config.Config) {
	entries, err := os.ReadDir(filepath.Dir(cfg.ProfileDir(profile.Default)))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !config.Named(entry.Name()) {
			continue
		}
		if _, _, err := checkpoints.AutoPrune(cfg.In(entry.Name())); err != nil {
			log.Warn().Str("profile", entry.Name()).Err(err).Msg("checkpoint auto-maintenance failed")
		}
	}
}
