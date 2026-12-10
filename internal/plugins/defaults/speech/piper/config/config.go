package config

import speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"

const (
	Name          = "piper"
	Key           = speechconfig.TTS + "." + Name
	Voice         = Key + ".voice"
	VoicesDir     = Key + ".voices_dir"
	LengthScale   = Key + ".length_scale"
	NoiseScale    = Key + ".noise_scale"
	NoiseWScale   = Key + ".noise_w_scale"
	Volume        = Key + ".volume"
	Normalize     = Key + ".normalize_audio"
	CUDA          = Key + ".use_cuda"
	SpeakerID     = Key + ".speaker_id"
	MaxTextLength = Key + "." + speechconfig.MaxTextLength
	// DefaultLimit is the default per-request character limit.
	DefaultLimit = 5000
	// VoicesFolder is the default custom voices path relative to the profile folder.
	VoicesFolder = "cache/piper-voices"
)
