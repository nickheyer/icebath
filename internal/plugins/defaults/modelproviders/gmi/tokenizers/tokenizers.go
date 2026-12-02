package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	gmiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gmi/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model GMI names by its repository of the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != gmiconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
