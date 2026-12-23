package lmstudio

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type releasing struct {
	loader *loader.Loader
}

// registerRunner registers the shutdown service that unloads idle-configured models on exit.
func registerRunner(registry *runner.Registry, l *loader.Loader) {
	registry.Register(releasing{loader: l})
}

// Sources returns nil because cleanup runs only on shutdown.
func (releasing) Sources() []runner.Source {
	return nil
}

func (releasing) Service() runner.Service {
	return runner.Service{Name: "lmstudio", Title: "LM Studio models",
		About: "Unloads LM Studio models loaded by icebath on shutdown when Idle timeout is set"}
}

// Start waits for shutdown and unloads models managed by the loader.
func (r releasing) Start(ctx context.Context, _ *runner.Runner) error {
	<-ctx.Done()
	if err := r.loader.Close(); err != nil {
		log.Warn().Err(err).Msg("Failed to unload some LM Studio models on shutdown")
	}
	return nil
}
