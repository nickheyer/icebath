package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	qwenoauthconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the open Qwen models of the version a model of Qwen's portal is of
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != qwenoauthconfig.Name {
		return nil
	}
	return openmodels.Sources(route.Model)
}
