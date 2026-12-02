package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	alibabacodingplanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibabacodingplan/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the open Qwen models of the version an API model is of, and of the other makers' models the coding plan serves
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != alibabacodingplanconfig.IntlName && route.Spec != alibabacodingplanconfig.CNName {
		return nil
	}
	return openmodels.Sources(route.Model)
}
