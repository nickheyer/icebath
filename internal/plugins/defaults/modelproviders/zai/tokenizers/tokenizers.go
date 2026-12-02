package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	zaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/zai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer Z.ai publishes with each GLM model on the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != zaiconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
