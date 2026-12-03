package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.STT, Title: "Groq", About: "Fast speech to text with a free tier and a Groq API key",
		Order: 20, Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "The Groq model that turns speech into text.", Default: DefaultModel, Env: []string{ModelEnv}},
			{Key: Language, Title: "Language", About: "The language of what you say.", Default: "", Empty: true, Follows: speechconfig.Language},
			{Key: BaseURL, Title: "Address", About: "The address Groq requests go to.", Default: DefaultBase, Env: []string{BaseURLEnv}, Advanced: true},
		}}})
}
