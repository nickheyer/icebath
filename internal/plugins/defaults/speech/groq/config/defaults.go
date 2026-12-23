package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	// What a Groq key looks like.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `gsk_[A-Za-z0-9]{10,}`},
	}})
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.STT, Title: "Groq", About: "Transcription through Groq, with a free tier",
		Order: 20, Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "Groq transcription model.", Help: "Leave empty to use the first model the service accepts.",
				Default: "", Empty: true, Env: []string{ModelEnv}},
			{Key: Language, Title: "Language", About: "Spoken language for transcription.", Default: "", Empty: true, Follows: speechconfig.Language},
			{Key: BaseURL, Title: "Address", About: "Groq API base URL.", Default: DefaultBase, Env: []string{BaseURLEnv}, Advanced: true},
			{Key: MaxRetries, Title: "Retries", About: "Maximum retries for failed requests.", Default: 1, Counts: "retries",
				Least: config.Num(0), Advanced: true},
			{Key: Timeout, Title: "Timeout", About: "Maximum request duration.", Default: 60, Counts: "seconds", Least: config.Num(1),
				Advanced: true},
		}}})
}
