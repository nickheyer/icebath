package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	tencenttokenhubconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/tencenttokenhub/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer Tencent publishes with each Hunyuan model on the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != tencenttokenhubconfig.TokenHubName && route.Spec != tencenttokenhubconfig.TokenPlanName {
		return nil
	}
	return openmodels.Sources(route.Model)
}
