package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: transportconfig.Key,
		Title:  "Anthropic messages API",
		About:  "Requests to providers that use the Anthropic messages API",
		Order:  20,
		Settings: []config.Setting{
			{Key: MaxTokens, Title: "Max output", About: "Default output token limit when a request does not specify one.",
				Help: "Leave empty to use the model limit.", Default: 0, Empty: true, Least: config.Num(1), Counts: "tokens", Advanced: true},
			{Key: Fallbacks, Title: "Provider fallback", About: "Allow Anthropic to use its fallback model for rejected requests.",
				Default: false, Advanced: true},
			{Key: BedrockBaseURL, Title: "Bedrock URL", About: "Bedrock runtime address for Anthropic Messages requests.",
				Help: "Leave empty to use the region default.", Default: "", Empty: true, Env: []string{BedrockBaseURLEnv}, Advanced: true},
		},
	}})
}
