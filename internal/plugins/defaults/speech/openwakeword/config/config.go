package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name  = "openwakeword"
	Key   = speechconfig.Wake + "." + Name
	Model = Key + ".model"
	// Extra is the Python environment name containing openWakeWord models and TensorFlow Lite.
	Extra = "wake-openwakeword"
)
