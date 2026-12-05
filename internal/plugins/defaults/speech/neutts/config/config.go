package config

import speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"

const (
	Name          = "neutts"
	Key           = speechconfig.TTS + "." + Name
	Device        = Key + ".device"
	Model         = Key + "." + speechconfig.ModelKey
	RefAudio      = Key + ".ref_audio"
	RefText       = Key + ".ref_text"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	DefaultDevice = "cpu"
	// Python set the engine runs in
	Extra = "neutts"
	// DefaultLimit is the character limit for one request when its setting is unset
	DefaultLimit = 2000
)

// SampleAudio and SampleText are the bundled sample's files, relative to the profile's folder.
const (
	SampleFolder = "cache/neutts_samples"
	SampleAudio  = SampleFolder + "/sample.wav"
	SampleText   = SampleFolder + "/sample.txt"
)
