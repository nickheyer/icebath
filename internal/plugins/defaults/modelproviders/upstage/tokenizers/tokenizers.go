package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	upstageconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/upstage/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer Upstage publishes on the hub for each Solar model of its API, in a repository of its own
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != upstageconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
