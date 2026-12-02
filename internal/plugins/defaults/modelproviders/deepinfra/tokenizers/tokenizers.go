package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model DeepInfra names by its repository of the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != deepinfraconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
