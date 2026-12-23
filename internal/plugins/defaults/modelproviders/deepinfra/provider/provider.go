package provider

import (
	deepinfraconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	base := deepinfraconfig.BaseURL
	return []provider.Spec{{
		Name:               deepinfraconfig.Name,
		Wording:            wording,
		Shape:              shape,
		DisplayName:        deepinfraconfig.Title,
		Description:        "Hosted open models",
		SignupURL:          "https://deepinfra.com/dash/api_keys",
		BaseURL:            base,
		BaseURLEnv:         deepinfraconfig.BaseURLEnv,
		ModelsURL:          provider.ModelsURL(base),
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{deepinfraconfig.APIKeyEnv},
		Aliases:            []string{"deep-infra", "deepinfra-ai"},
		VisionToolMessages: true,
		ModelsDevID:        deepinfraconfig.Name,
	}}
}

// wording declares the input length refusal DeepInfra's servers send.
var wording = []provider.Wording{{Reason: provider.ReasonContextOverflow, Phrases: []string{"exceeds maximum input length"}}}
