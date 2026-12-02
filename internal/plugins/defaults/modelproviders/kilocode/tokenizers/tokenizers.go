package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	kilocodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kilocode/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model a Kilo gateway id names by its maker and name, wherever its maker publishes it
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != kilocodeconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
