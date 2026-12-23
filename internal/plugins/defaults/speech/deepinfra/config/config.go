package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name       = "deepinfra"
	KeyEnv     = "DEEPINFRA_API_KEY"
	BaseURLEnv = "DEEPINFRA_BASE_URL"
	Link       = "https://deepinfra.com/dash/api_keys"
)

// Speech
const (
	TTS           = speechconfig.TTS + "." + Name
	TTSBaseURL    = TTS + "." + speechconfig.BaseURL
	TTSModel      = TTS + "." + speechconfig.ModelKey
	Speed         = TTS + "." + speechconfig.ServiceSpeed
	Voice         = TTS + ".voice"
	MaxTextLength = TTS + "." + speechconfig.MaxTextLength
	// Language is sent as lang_code, and Consent as consent_attestation for custom cloned voices.
	Language = TTS + ".language"
	Consent  = TTS + ".consent_attestation"
)

// Speech recognition
const (
	STT        = speechconfig.STT + "." + Name
	STTBaseURL = STT + "." + speechconfig.BaseURL
	STTModel   = STT + "." + speechconfig.ModelKey
	MaxRetries = STT + ".max_retries"
	Timeout    = STT + ".timeout"
)
