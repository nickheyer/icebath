package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model LM Studio serves, which it names by its maker and name as the hub does
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != lmstudioconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
