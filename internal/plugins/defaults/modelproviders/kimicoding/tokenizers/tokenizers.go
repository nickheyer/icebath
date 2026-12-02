package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	kimicodingconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/kimicoding/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tiktoken vocabulary and chat template Moonshot publishes with each Kimi model on the hub, the one of its newest coding model for
// Kimi for Coding
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != kimicodingconfig.GlobalName && route.Spec != kimicodingconfig.CNName {
		return nil
	}
	return openmodels.Sources(route.Model)
}
