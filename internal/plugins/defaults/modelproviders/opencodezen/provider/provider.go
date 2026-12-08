package provider

import (
	opencodezenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/opencodezen/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	zenBase := opencodezenconfig.ZenBaseURL
	goBase := opencodezenconfig.GoBaseURL
	return []provider.Spec{{
		Name:               opencodezenconfig.ZenName,
		ReservedTools:      reserved,
		Shape:              shape,
		RequestHeaders:     session,
		DisplayName:        opencodezenconfig.ZenTitle,
		Description:        "Models picked by OpenCode for coding",
		BaseURL:            zenBase,
		BaseURLEnv:         opencodezenconfig.ZenBaseURLEnv,
		ModelsURL:          provider.ModelsURL(zenBase),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{opencodezenconfig.ZenAPIKeyEnv},
		Aliases:            []string{"opencode", "opencode_zen", "zen"},
		Headers:            attribution(),
		Aggregator:         true,
		VisionToolMessages: true,
		ModelsDevID:        "opencode",
	}, {
		Name:              opencodezenconfig.GoName,
		ReservedTools:     reserved,
		Shape:             shape,
		RequestHeaders:    session,
		DisplayName:       opencodezenconfig.GoTitle,
		Description:       "Open coding models, with your plan's key",
		BaseURL:           goBase,
		BaseURLEnv:        opencodezenconfig.GoBaseURLEnv,
		ModelsURL:         provider.ModelsURL(goBase),
		Mode:              provider.ModeChatCompletions,
		Auth:              provider.AuthAPIKey,
		KeyEnv:            []string{opencodezenconfig.GoAPIKeyEnv},
		Aliases:           []string{"opencode_go", "go", "opencode-go-sub"},
		Headers:           attribution(),
		Aggregator:        true,
		RefuseToolImages:  true,
		ModelsDevID:       opencodezenconfig.GoName,
		MetadataHostnames: []string{"opencode.ai"},
		AccountUsage:      goUsage,
	}}
}

// attribution returns the attribution headers OpenCode's backends read, with icebath's user agent.
func attribution() map[string]string {
	headers := provider.Attribution()
	headers["User-Agent"] = provider.UserAgent("IcebathAgent")
	return headers
}
