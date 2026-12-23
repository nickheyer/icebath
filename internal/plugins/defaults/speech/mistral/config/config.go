package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name        = "mistral"
	KeyEnv      = "MISTRAL_API_KEY"
	Link        = "https://console.mistral.ai/"
	DefaultBase = "https://api.mistral.ai"
)

// Speech
const (
	TTS           = speechconfig.TTS + "." + Name
	TTSBaseURL    = TTS + "." + speechconfig.BaseURL
	TTSModel      = TTS + "." + speechconfig.ModelKey
	VoiceID       = TTS + ".voice_id"
	MaxTextLength = TTS + "." + speechconfig.MaxTextLength
)

// Speech recognition
const (
	STT         = speechconfig.STT + "." + Name
	STTModel    = STT + "." + speechconfig.ModelKey
	STTLanguage = STT + ".language"
)
