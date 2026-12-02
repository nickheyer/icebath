package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	openaiapiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tiktoken encoding each OpenAI model reads, as tiktoken names it, and gpt-oss's tokenizer and chat template from the hub; a model
// tiktoken names no encoding for is counted by OpenAI
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != openaiapiconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
