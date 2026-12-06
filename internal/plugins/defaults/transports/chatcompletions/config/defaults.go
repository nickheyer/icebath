package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: transportconfig.Key,
		Title:  "Chat completions API",
		About:  "Requests to providers that use OpenAI chat completions",
		Into:   transportconfig.Key,
		Settings: []config.Setting{
			{Key: ReasoningEcho, Title: "Echo chat completions reasoning", About: "Include earlier model reasoning in subsequent requests.",
				Default: false, Advanced: true},
		},
	}})
}
