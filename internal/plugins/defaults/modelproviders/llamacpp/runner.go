package llamacpp

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

type supervising struct {
	config *config.Config
	engine *engine.Engine
}

// registerRunner registers llama.cpp server supervision with the background runner.
func registerRunner(registry *runner.Registry, cfg *config.Config, e *engine.Engine) {
	registry.Register(supervising{config: cfg, engine: e})
}

// Sources returns nil because server supervision is a background service, not an interactive run source.
func (supervising) Sources() []runner.Source {
	return nil
}

func (supervising) Service() runner.Service {
	return runner.Service{Name: "local-models", Title: "llama.cpp",
		About: "Supervises the local model server, restarting on crashes, unloading idle models, and stopping when unused"}
}

// Start supervises the shared llama.cpp server for the settings directory, waiting to take over if another instance owns the lock.
func (s supervising) Start(ctx context.Context, _ *runner.Runner) error {
	return s.engine.Supervise(ctx, s.config)
}

// Unready returns the reason the server supervisor is not ready, if any.
func (s supervising) Unready() string {
	return s.engine.Unready()
}
