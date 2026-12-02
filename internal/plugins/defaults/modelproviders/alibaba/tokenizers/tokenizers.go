package tokenizers

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	alibabaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizer of the open Qwen models of the version an API model is of, and of the other makers' models Model Studio serves
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	switch route.Spec {
	case alibabaconfig.IntlName, alibabaconfig.CNName, alibabaconfig.TokenPlanName, alibabaconfig.TokenPlanCNName:
		return openmodels.Sources(route.Model)
	}
	return nil
}
