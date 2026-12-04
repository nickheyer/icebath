package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizers of the models Copilot serves whose makers publish them, OpenAI's encodings among them. None for an agent Copilot runs
// itself, whose model is its own
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != githubcopilotconfig.CopilotName {
		return nil
	}
	return openmodels.Sources(route.Model)
}
