package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	azurefoundryconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model a deployment serves, where the deployment is named after it as Foundry names deployments by default:
// OpenAI's encodings, and the hub's repositories of the open models Foundry serves
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != azurefoundryconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
