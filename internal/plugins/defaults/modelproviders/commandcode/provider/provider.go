package provider

import (
	commandcodeconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               commandcodeconfig.ChatName,
		Wording:            wording,
		Shape:              shape,
		DisplayName:        commandcodeconfig.ChatTitle,
		Description:        "Multiple providers behind a single API key",
		SignupURL:          "https://commandcode.ai/",
		BaseURL:            commandcodeconfig.ChatBaseURL,
		BaseURLEnv:         commandcodeconfig.ChatBaseURLEnv,
		ModelsURL:          commandcodeconfig.ModelsURL,
		Mode:               provider.ModeChatCompletions,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{commandcodeconfig.APIKeyEnv},
		Aliases:            []string{"commandcode-chat"},
		VisionToolMessages: true,
		ModelsDevID:        commandcodeconfig.ChatName,
	}, {
		Name:               commandcodeconfig.AnthropicName,
		DisplayName:        commandcodeconfig.AnthropicTitle,
		Description:        "Anthropic Messages models via CommandCode",
		SignupURL:          "https://commandcode.ai/",
		BaseURL:            commandcodeconfig.AnthropicBaseURL,
		BaseURLEnv:         commandcodeconfig.AnthropicBaseURLEnv,
		ModelsURL:          commandcodeconfig.ModelsURL,
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{commandcodeconfig.APIKeyEnv},
		VisionToolMessages: true,
		ModelsDevID:        commandcodeconfig.ChatName,
	}}
}

// wording declares the answer Command Code's gateway sends when the upstream model is unavailable, while the key is fine.
var wording = []provider.Wording{{Reason: provider.ReasonOverloaded,
	Phrases: []string{"upstream model provider is temporarily unavailable. please try again in a moment."}}}
