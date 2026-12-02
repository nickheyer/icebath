package tokenizers

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	huggingfaceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the repository of the hub the router serves, the policy or provider after its colon, such as :fastest, dropped
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != huggingfaceconfig.Name {
		return nil
	}
	repo, _, _ := strings.Cut(route.Model, ":")
	return openmodels.Sources(repo)
}
