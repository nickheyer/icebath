package xiaomi

import (
	xiaomiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xiaomi/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func registerProvider(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := xiaomiconfig.BaseURL
	return []provider.Spec{{
		Name:              xiaomiconfig.Name,
		EchoesReasoning:   true,
		DisplayName:       xiaomiconfig.Title,
		BaseURL:           base,
		BaseURLEnv:        xiaomiconfig.BaseURLEnv,
		ModelsURL:         provider.ModelsURL(base),
		Mode:              provider.ModeChatCompletions,
		Auth:              provider.AuthAPIKey,
		KeyEnv:            []string{xiaomiconfig.APIKeyEnv},
		Aliases:           []string{"mimo", "xiaomi-mimo"},
		Vision:            true,
		RefuseToolImages:  true,
		ModelsDevID:       xiaomiconfig.Name,
		ListingRefusesKey: true,
		MetadataHostnames: []string{"xiaomimimo.com"},
		ListPrices:        "xiaomimimo.com",
	}}
}
