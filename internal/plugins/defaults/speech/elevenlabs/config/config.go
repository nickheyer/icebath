package config

import speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"

const (
	Name   = "elevenlabs"
	KeyEnv = "ELEVENLABS_API_KEY"
	Link   = "https://elevenlabs.io/"
	// KeysLink is the ElevenLabs API key management page.
	KeysLink = "https://elevenlabs.io/app/settings/api-keys"
)

// Speech
const (
	TTS              = speechconfig.TTS + "." + Name
	TTSBaseURL       = TTS + "." + speechconfig.BaseURL
	ModelID          = TTS + ".model_id"
	StreamingModelID = TTS + ".streaming_model_id"
	VoiceID          = TTS + ".voice_id"
	MaxTextLength    = TTS + "." + speechconfig.MaxTextLength
	DefaultBase      = "https://api.elevenlabs.io"
)

// Speech recognition
const (
	STT            = speechconfig.STT + "." + Name
	STTBaseURL     = STT + "." + speechconfig.BaseURL
	STTModelID     = STT + ".model_id"
	LanguageCode   = STT + ".language_code"
	Diarize        = STT + ".diarize"
	TagAudioEvents = STT + ".tag_audio_events"
	// RealtimeModelID is the setting key for the live transcription model.
	RealtimeModelID = STT + ".realtime_model_id"
	DefaultSTTBase  = "https://api.elevenlabs.io/v1"
	STTBaseURLEnv   = "ELEVENLABS_STT_BASE_URL"
	STTModelEnv     = "STT_ELEVENLABS_MODEL"
)
