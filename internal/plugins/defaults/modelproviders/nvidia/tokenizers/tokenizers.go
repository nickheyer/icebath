package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	nvidiaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer NVIDIA publishes with each Nemotron model on the hub, and those of the other makers' models it serves
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != nvidiaconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
