package tokenizers

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	vertexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/vertex/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// The tokenizers of the open models Vertex serves as a service, Gemma's and the other makers', from the hub; Google publishes none of
// Gemini's
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != vertexconfig.Name {
		return nil
	}
	// Vertex names a model it serves as a service with -maas after it
	return openmodels.Sources(strings.TrimSuffix(route.Model, "-maas"))
}
