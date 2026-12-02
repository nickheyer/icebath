package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	arceeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/arcee/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer Arcee publishes with each Trinity model on the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != arceeconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
