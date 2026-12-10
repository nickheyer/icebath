package config

import speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"

const (
	Name    = "porcupine"
	Key     = speechconfig.Wake + "." + Name
	Keyword = Key + ".keyword"
	// Extra is the Python environment name for Porcupine.
	Extra = "wake-porcupine"
)
