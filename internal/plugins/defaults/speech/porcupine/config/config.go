package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name    = "porcupine"
	Key     = speechconfig.Wake + "." + Name
	Keyword = Key + ".keyword"
	// Extra is the Python environment name for Porcupine.
	Extra = "wake-porcupine"
	// KeyEnv holds the Picovoice access key Porcupine needs.
	KeyEnv = "PORCUPINE_ACCESS_KEY"
	// KeyLink is where Picovoice hands out free access keys.
	KeyLink = "https://console.picovoice.ai"
)
