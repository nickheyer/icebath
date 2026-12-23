package alibaba

import (
	"context"
	"strings"

	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

type sections struct{}

func registerPrompt(registry *prompt.Registry) {
	registry.Register(sections{})
}

// Sections injects the configured model ID into the system prompt because Alibaba Cloud may report a different model name in API responses.
func (sections) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Kind != alibabaconfig.Name || env.Model == "" {
		return nil, nil
	}
	short := env.Model[strings.LastIndex(env.Model, "/")+1:]
	return []prompt.Section{{Tier: prompt.Stable, Name: "model identity", Text: "You are powered by the model named " + short + ". " +
		"The exact model ID is " + env.Model + ". " +
		"When asked what model you are, always answer based on this information, not on any model name returned by the API."}}, nil
}
