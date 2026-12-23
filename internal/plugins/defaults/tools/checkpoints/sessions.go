package checkpoints

import (
	"context"
	"os"
	"path/filepath"
	"runtime/debug"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// pruneEvery is how often a running server looks whether checkpoint cleanup is due. The cleanup's own interval decides whether a look
// cleans anything.
const pruneEvery = time.Hour

// registerSessions keeps old checkpoints pruned while the server runs and forgets session state on release.
func registerSessions(registry *sessions.Registry, cfg *config.Config, forget func(session string)) {
	registry.OnStart(func(ctx context.Context) { pruning(ctx, cfg) })
	registry.OnRelease(func(_ context.Context, session string) { forget(session) })
}

// pruning runs the checkpoint cleanup when the server starts and looks again every hour until ctx ends, so a server that stays up for
// weeks keeps its checkpoints within their limits.
func pruning(ctx context.Context, cfg *config.Config) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		pruned(cfg)
		timer.Reset(pruneEvery)
	}
}

// pruned runs one cleanup pass. A panic in it is logged and ends that pass alone, so the next look still runs and the server stays up.
func pruned(cfg *config.Config) {
	defer func() {
		if cause := recover(); cause != nil {
			log.Error().Interface("panic", cause).Bytes("stack", debug.Stack()).Msg("Checkpoint cleanup panicked; it is tried again at the next look")
		}
	}()
	prune(cfg)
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
