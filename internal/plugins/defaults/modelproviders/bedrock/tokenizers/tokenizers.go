package tokenizers

import (
	"context"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openmodels"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tokenizers"
)

type published struct{}

func Register(registry *tokenizers.Registry) {
	registry.Register(published{})
}

// Starts of an inference profile's id that name the regions it routes in
var regions = []string{"us", "eu", "apac", "global", "jp", "au", "ca", "us-gov"}

// A model's version as Bedrock writes it after its name, such as :0
var revision = regexp.MustCompile(`:\d+$`)

// The tokenizer of the model a Bedrock id names, us.meta.llama4-maverick-17b-instruct-v1:0 read as meta's llama4-maverick-17b-instruct
// and deepseek.v3.2 as DeepSeek's deepseek-v3.2, wherever its maker publishes it
func (published) Tokenizers(_ context.Context, _ *config.Config, route provider.Route) []tokenizers.Source {
	if route.Spec != bedrockconfig.Name {
		return nil
	}
	id := revision.ReplaceAllString(strings.ToLower(route.Model), "")
	if region, rest, ok := strings.Cut(id, "."); ok && slices.Contains(regions, region) {
		id = rest
	}
	vendor, name, ok := strings.Cut(id, ".")
	if !ok {
		return openmodels.Sources(id)
	}
	// DeepSeek's names start with deepseek- everywhere but here
	if vendor == "deepseek" && !strings.HasPrefix(name, "deepseek") {
		name = "deepseek-" + name
	}
	return openmodels.Sources(vendor + "/" + name)
}
