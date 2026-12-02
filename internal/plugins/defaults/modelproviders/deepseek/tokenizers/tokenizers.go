package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	deepseekconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepseek/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer DeepSeek publishes with each of its models on the hub, its API's names for the newest ones among them
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != deepseekconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
