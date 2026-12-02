package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	openaicodexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tiktoken encoding each model of a ChatGPT subscription reads, as tiktoken names it for OpenAI's models
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != openaicodexconfig.Name {
		return nil
	}
	return openmodels.OpenAI(route.Model)
}
