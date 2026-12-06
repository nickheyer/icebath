package llamacpp

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type supervising struct {
	config *config.Config
	engine *engine.Engine
}

// Registers the supervision of the local model server as a service of the runner
func registerRunner(registry *runner.Registry, cfg *config.Config, e *engine.Engine) {
	registry.Register(supervising{config: cfg, engine: e})
}

// Runs started: none, supervising the server is no run
func (supervising) Sources() []runner.Source {
	return nil
}

func (supervising) Service() runner.Service {
	return runner.Service{Name: "local-models", Title: "llama.cpp",
		About: "Keeps the local model server well: restarts it, unloads idle models and stops it when nothing uses it"}
}

// Supervises the server of the settings folder while this icebath is the one that does, waiting its turn otherwise
func (s supervising) Start(ctx context.Context, _ *runner.Runner) error {
	return s.engine.Supervise(ctx, s.config)
}

// Why the supervision is not well, such as a server that could not start again
func (s supervising) Unready() string {
	return s.engine.Unready()
}
