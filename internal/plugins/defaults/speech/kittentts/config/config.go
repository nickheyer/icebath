package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name          = "kittentts"
	Key           = speechconfig.TTS + "." + Name
	Model         = Key + "." + speechconfig.ModelKey
	Voice         = Key + ".voice"
	Speed         = Key + "." + speechconfig.ServiceSpeed
	CleanText     = Key + ".clean_text"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	// Extra is the optional Python package set required by KittenTTS.
	Extra = "kittentts"
	// DefaultLimit is the default per-request character limit for KittenTTS.
	DefaultLimit = 2000
)
