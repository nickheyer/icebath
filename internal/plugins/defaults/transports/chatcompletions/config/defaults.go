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
		Order:  30,
		Settings: []config.Setting{
			{Key: ReasoningEcho, Title: "Include reasoning", About: "Include earlier model reasoning in subsequent requests.",
				Help: "Required by some providers.", Default: false, Advanced: true},
		},
	}})
}
