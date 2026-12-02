package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	minimaxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer MiniMax publishes with each of its models on the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	switch route.Spec {
	case minimaxconfig.GlobalName, minimaxconfig.CNName, minimaxconfig.OAuthName:
		return openmodels.Sources(route.Model)
	}
	return nil
}
