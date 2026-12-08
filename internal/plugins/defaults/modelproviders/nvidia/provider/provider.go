package provider

import (
	nvidiaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/nvidia/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := nvidiaconfig.BaseURL
	return []provider.Spec{{
		Name:               nvidiaconfig.Name,
		Messages:           messages,
		RequestHeaders:     headers,
		DisplayName:        nvidiaconfig.Title,
		SignupURL:          "https://build.nvidia.com/",
		BaseURL:            base,
		BaseURLEnv:         nvidiaconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{nvidiaconfig.APIKeyEnv},
		Aliases:            []string{"nvidia-nim", "nim", "build-nvidia"},
		VisionToolMessages: true,
		ForwardMaxTokens:   true,
		DefaultMaxTokens:   16384,
		ModelsDevID:        nvidiaconfig.Name,
		Billing:            []provider.Billing{{Label: "NVIDIA", URL: "https://build.nvidia.com/settings/billing"}},
	}}
}
