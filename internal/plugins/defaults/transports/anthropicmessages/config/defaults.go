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
			{Key: MaxTokens, Title: "Max output", About: "The most tokens one reply may take when the request sets no limit.",
				Help: "Empty takes the model's limit.", Default: 0, Empty: true, Least: config.Num(1), Counts: "tokens", Advanced: true},
			{Key: Fallbacks, Title: "Use fallback model", About: "Let the Anthropic API answer a refused request with its own fallback model.",
				Default: false, Advanced: true},
			{Key: BedrockBaseURL, Title: "Claude on Bedrock address", About: "The address Claude on Bedrock is reached at.",
				Help: "Empty takes the region's address.", Default: "", Empty: true, Env: []string{BedrockBaseURLEnv}, Advanced: true},
		},
	}})
}
