package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the Gemma models the Gemini API serves, from the hub. Google publishes none of Gemini's, whose requests Google counts
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != geminiconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
