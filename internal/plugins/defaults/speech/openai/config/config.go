package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const Name = "openai"

// Keys
const (
	// AudioKeyEnv is the dedicated key OpenAI audio services prefer over KeyEnv.
	AudioKeyEnv = "VOICE_TOOLS_OPENAI_KEY"
	KeyEnv      = "OPENAI_API_KEY"
)

// Speech
const (
	TTS                = speechconfig.TTS + "." + Name
	TTSBaseURL         = TTS + "." + speechconfig.BaseURL
	TTSModel           = TTS + "." + speechconfig.ModelKey
	TTSVoice           = TTS + ".voice"
	TTSLanguage        = TTS + ".language"
	ConsentAttestation = TTS + ".consent_attestation"
	Speed              = TTS + "." + speechconfig.ServiceSpeed
	PCMSampleRate      = TTS + ".pcm_sample_rate"
	MaxTextLength      = TTS + "." + speechconfig.MaxTextLength
	DefaultRate        = 24000
)

// Speech recognition
const (
	STT            = speechconfig.STT + "." + Name
	STTBaseURL     = STT + "." + speechconfig.BaseURL
	STTModel       = STT + "." + speechconfig.ModelKey
	StreamingModel = STT + ".streaming_model"
	STTLanguage    = STT + ".language"
	MaxRetries     = STT + ".max_retries"
	Timeout        = STT + ".timeout"
	BaseURLEnv     = "STT_OPENAI_BASE_URL"
	ModelEnv       = "STT_OPENAI_MODEL"
)

// Live voice
const (
	Live        = speechconfig.Live + "." + Name
	LiveModel   = Live + "." + speechconfig.ModelKey
	LiveVoice   = Live + ".voice"
	LiveBaseURL = Live + "." + speechconfig.BaseURL
)
