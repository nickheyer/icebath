package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name          = "neutts"
	Key           = speechconfig.TTS + "." + Name
	Device        = Key + ".device"
	Model         = Key + "." + speechconfig.ModelKey
	RefAudio      = Key + ".ref_audio"
	RefText       = Key + ".ref_text"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	DefaultDevice = "cpu"
	// Extra is the Python environment name for NeuTTS.
	Extra = "neutts"
	// DefaultLimit is the default per-request character limit.
	DefaultLimit = 2000
)

// SampleAudio and SampleText are the bundled reference sample paths relative to the profile folder.
const (
	SampleFolder = "cache/neutts_samples"
	SampleAudio  = SampleFolder + "/sample.wav"
	SampleText   = SampleFolder + "/sample.txt"
)
