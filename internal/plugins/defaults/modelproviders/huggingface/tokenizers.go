package huggingface

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	huggingfaceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/huggingface/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
)

type routed struct{}

func registerTokenizers(registry *tokenizers.Registry) {
	registry.Register(routed{})
}

// Tokenizers extracts the Hugging Face repository from a router model ID, stripping any ":provider" or policy suffix.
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
