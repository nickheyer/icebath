package provider

import (
	fireworksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/fireworks/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := fireworksconfig.BaseURL
	return []provider.Spec{{
		Name:               fireworksconfig.Name,
		Wording:            wording,
		Shape:              shape,
		Carriers:           []string{"reasoning_content"},
		DisplayName:        fireworksconfig.Title,
		Description:        "Hosted open models",
		SignupURL:          "https://app.fireworks.ai/settings/users/api-keys",
		BaseURL:            base,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{fireworksconfig.APIKeyEnv},
		Aliases:            []string{"fireworks-ai", "fw"},
		Headers:            map[string]string{"HTTP-Referer": "https://github.com/lotekrelay/icebath", "X-Title": "Icebath Agent", "User-Agent": provider.UserAgent("IcebathAgent")},
		VisionToolMessages: true,
		ModelsDevID:        "fireworks-ai",
		Billing:            []provider.Billing{{Label: "Fireworks AI", URL: "https://fireworks.ai/account/billing", Hosts: []string{"fireworks.ai"}}},
	}}
}

// wording declares the input length refusal Fireworks' servers send.
var wording = []provider.Wording{{Reason: provider.ReasonContextOverflow, Phrases: []string{"maximum allowed input length"}}}
