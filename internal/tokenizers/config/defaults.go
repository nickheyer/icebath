package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Tokenizers",
		About: "Token counting and downloads",
		Group: config.GroupModels,
		Order: 60,
		Settings: []config.Setting{
			{Key: Fetch, Title: "Offer downloads", About: "Offer to download a tokenizer when first counting tokens for a model.",
				Help:    "Without a tokenizer, token counts are estimated from text length.",
				Default: true},
			{Key: Hub, Title: "Model hub", About: "Download source for open-model tokenizers.",
				Help: "Use Hugging Face or a compatible mirror.", Default: HubURL, Env: []string{"HF_ENDPOINT"},
				Advanced: true},
			{Key: AskProvider, Title: "Provider counting", About: "Ask the provider to count a request before using a local tokenizer.",
				Help: "Used when exact counts are needed to decide whether to summarize a session.", Default: true, Advanced: true},
		},
	}})
}
