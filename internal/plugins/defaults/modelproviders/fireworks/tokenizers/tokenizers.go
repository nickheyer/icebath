package tokenizers

import (
	"context"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	fireworksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// A version's point as Fireworks writes it in a model's name, such as 5p2 for 5.2
var point = regexp.MustCompile(`(\d)p(\d)`)

// The tokenizer of the model a Fireworks path names, accounts/fireworks/models/glm-5p2 read as glm-5.2, wherever its maker publishes it
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != fireworksconfig.Name {
		return nil
	}
	name := route.Model[strings.LastIndex(route.Model, "/")+1:]
	return openmodels.Sources(point.ReplaceAllString(name, "$1.$2"))
}
