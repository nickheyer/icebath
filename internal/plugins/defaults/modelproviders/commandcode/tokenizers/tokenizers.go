package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/internal/config"
	commandcodeconfig "github.com/nickheyer/icebath/internal/plugins/defaults/modelproviders/commandcode/config"
	"github.com/nickheyer/icebath/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/internal/provider"
	"github.com/nickheyer/icebath/internal/tokenizers"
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
