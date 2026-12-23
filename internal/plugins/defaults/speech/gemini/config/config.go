package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name          = "gemini"
	Key           = speechconfig.TTS + "." + Name
	AudioTags     = Key + ".audio_tags"
	BaseURL       = Key + "." + speechconfig.BaseURL
	Model         = Key + "." + speechconfig.ModelKey
	PersonaFile   = Key + ".persona_prompt_file"
	Voice         = Key + ".voice"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	KeyEnv        = "GEMINI_API_KEY"
	GoogleKeyEnv  = "GOOGLE_API_KEY"
	BaseURLEnv    = "GEMINI_BASE_URL"
	Link          = "https://aistudio.google.com/app/apikey"
)
