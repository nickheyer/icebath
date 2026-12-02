package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	ollamacloudconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/ollamacloud/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model an Ollama name gives, its size after the colon kept as part of the name and a cloud tag dropped,
// wherever its maker publishes it
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != ollamacloudconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
