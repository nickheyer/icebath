package huggingface

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	huggingfaceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type routed struct{}

func registerTokenizers(registry *tokenizers.Registry) {
	registry.Register(routed{})
}

// Tokenizers returns the hub repository in a router id. The router's ids are hub repositories, with a routing policy or an inference
// provider after a colon, which is not part of the repository.
func (routed) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != huggingfaceconfig.Name {
		return nil
	}
	repo, _, _ := strings.Cut(route.Model, ":")
	if source, ok := tokenizers.RepoSource(repo); ok {
		return []tokenizers.Source{source}
	}
	return nil
}
