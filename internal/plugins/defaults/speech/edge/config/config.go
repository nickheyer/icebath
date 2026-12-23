package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name          = "edge"
	Key           = speechconfig.TTS + "." + Name
	Voice         = Key + ".voice"
	Speed         = Key + "." + speechconfig.ServiceSpeed
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	// DefaultLimit is the default per-request character limit for Edge TTS.
	DefaultLimit = 5000
)
