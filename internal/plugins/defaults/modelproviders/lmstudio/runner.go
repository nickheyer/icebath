package lmstudio

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type releasing struct {
	loader *loader.Loader
}

// Registers the unloading of the models icebath had LM Studio load as a service of the runner
func registerRunner(registry *runner.Registry, l *loader.Loader) {
	registry.Register(releasing{loader: l})
}

// Runs started: none, unloading models is no run
func (releasing) Sources() []runner.Source {
	return nil
}

func (releasing) Service() runner.Service {
	return runner.Service{Name: "lmstudio", Title: "LM Studio models",
		About: "Unloads the models icebath had LM Studio load as icebath stops, where Unload after asks them to go"}
}

// Waits until icebath stops, then unloads the models it loaded that Unload after has go once unasked: they are asked no more
func (r releasing) Start(ctx context.Context, _ *runner.Runner) error {
	<-ctx.Done()
	if err := r.loader.Close(); err != nil {
		log.Warn().Err(err).Msg("LM Studio did not unload every model icebath loaded as it stopped")
	}
	return nil
}
