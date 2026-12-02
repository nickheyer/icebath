package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	commandcodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model a Command Code id names, wherever its maker publishes it
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != commandcodeconfig.ChatName && route.Spec != commandcodeconfig.AnthropicName {
		return nil
	}
	return openmodels.Sources(route.Model)
}
