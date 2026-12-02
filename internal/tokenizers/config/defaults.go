package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:   Key,
		Title: "Tokenizers",
		About: "How the tokens a model reads are counted",
		Group: config.GroupModels,
		Order: 60,
		Settings: []config.Setting{
			{Key: Fetch, Title: "Download when needed", About: "Download the tokenizer of a model the first time its tokens are counted.",
				Help:    "When off, only tokenizers already on this computer count tokens, and the rest is estimated from the length of the text.",
				Default: true},
			{Key: Hub, Title: "Model hub", About: "Where the tokenizers of open models are downloaded from.",
				Help: "The Hugging Face hub, or a mirror of it that answers the same way.", Default: HubURL, Env: []string{"HF_ENDPOINT"},
				Advanced: true},
			{Key: AskProvider, Title: "Ask the provider", About: "Have the provider count a request when no tokenizer of its model is here.",
				Help: "Only when a choice rests on the exact number, such as when to summarize a long session.", Default: true, Advanced: true},
		},
	}})
}
