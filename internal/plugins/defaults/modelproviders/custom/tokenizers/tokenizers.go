package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	customconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/custom/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model an endpoint a person set up serves, where its name is the model's, as servers such as vLLM name a model
// by its repository of the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != customconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
