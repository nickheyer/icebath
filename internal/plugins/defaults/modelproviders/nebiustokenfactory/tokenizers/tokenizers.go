package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/internal/config"
	nebiustokenfactoryconfig "github.com/nickheyer/icebath/internal/plugins/defaults/modelproviders/nebiustokenfactory/config"
	"github.com/nickheyer/icebath/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/internal/provider"
	"github.com/nickheyer/icebath/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the model Nebius names by its repository of the hub
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != nebiustokenfactoryconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
