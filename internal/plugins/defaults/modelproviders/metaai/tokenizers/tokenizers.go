package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	metaaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/metaai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer Meta publishes with each Llama model and each open Muse model on the hub; none of the Muse models it serves alone
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != metaaiconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
