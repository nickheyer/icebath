package provider

import (
	commandcodeconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/commandcode/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

type specs struct{}

func Register(registry *provider.Registry) {
	registry.Register(specs{})
}

func (specs) Specs() []provider.Spec {
	return []provider.Spec{{
		Name:               commandcodeconfig.ChatName,
		Shape:              shape,
		DisplayName:        commandcodeconfig.ChatTitle,
		Description:        "Many companies' models behind one API key",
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
		Description:        "Models that answer the Anthropic Messages API, with a CommandCode key",
		SignupURL:          "https://commandcode.ai/",
		BaseURL:            commandcodeconfig.AnthropicBaseURL,
		BaseURLEnv:         commandcodeconfig.AnthropicBaseURLEnv,
		ModelsURL:          commandcodeconfig.ModelsURL,
		Mode:               provider.ModeAnthropicMessages,
		Auth:               provider.AuthAPIKey,
		KeyEnv:             []string{commandcodeconfig.APIKeyEnv},
		Aliases:            []string{"commandcode-claude"},
		VisionToolMessages: true,
		ModelsDevID:        commandcodeconfig.ChatName,
	}}
}
