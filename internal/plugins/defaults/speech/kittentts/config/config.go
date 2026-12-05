package config

import speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"

const (
	Name          = "kittentts"
	Key           = speechconfig.TTS + "." + Name
	Model         = Key + "." + speechconfig.ModelKey
	Voice         = Key + ".voice"
	Speed         = Key + "." + speechconfig.ServiceSpeed
	CleanText     = Key + ".clean_text"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	// Python set the engine runs in
	Extra = "kittentts"
	// DefaultLimit is the character limit for one request when its setting is unset
	DefaultLimit = 2000
)
