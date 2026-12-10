package config

import "time"

// Voice input and spoken reply settings.
const (
	Voice              = "voice"
	Input              = Voice + ".input_enabled"
	SpeakReplies       = Voice + ".speak_replies"
	SpeakScope         = Voice + ".speak_scope"
	SubmitMode         = Voice + ".submit_mode"
	BargeIn            = Voice + ".barge_in"
	BargeInGrace       = Voice + ".barge_in_grace_seconds"
	BargeInMultiplier  = Voice + ".barge_in_threshold_multiplier"
	Beep               = Voice + ".beep_enabled"
	BeepVolume         = Voice + ".beep_volume"
	Debug              = Voice + ".debug"
	MaxRecording       = Voice + ".max_recording_seconds"
	SilenceDuration    = Voice + ".silence_duration"
	SilenceThreshold   = Voice + ".silence_threshold"
	StopPhrases        = Voice + ".stop_phrases"
	ThinkingSound      = Voice + ".thinking_sound"
	DebugEnv           = "ICEBATH_VOICE_DEBUG"
	SubmitDirect       = "direct"
	SubmitDraft        = "draft"
	ScopeAll           = "all"
	ScopeVoiceOnly     = "voice_only"
	DefaultSilence     = 200
	DefaultSilenceSecs = 3.0
	DefaultBeepVolume  = 0.3
)

// Text to speech
const (
	TTS               = "tts"
	TTSProvider       = TTS + ".provider"
	Speed             = TTS + ".speed"
	PluginVoice       = TTS + ".voice"
	PluginModel       = TTS + ".model"
	OutputFormat      = TTS + ".output_format"
	Latency           = TTS + ".optimize_streaming_latency"
	KeepWarm          = TTS + ".keep_warm_seconds"
	Delivery          = TTS + ".delivery_profiles"
	TTSCommands       = TTS + ".providers"
	StreamingMinLen   = TTS + ".streaming.min_len"
	StreamingProvider = TTS + ".streaming.provider"
	DefaultVoice      = "edge"
	// AutoStreaming tries each streaming TTS service in order.
	AutoStreaming = "auto"
)

// Speech to text
const (
	STT             = "stt"
	STTEnabled      = STT + ".enabled"
	STTProvider     = STT + ".provider"
	EchoTranscripts = STT + ".echo_transcripts"
	Language        = STT + ".language"
	Prompt          = STT + ".prompt"
	Streaming       = STT + ".streaming"
	TrimSilence     = STT + ".cloud_trim_silence"
	TrimThreshold   = STT + ".cloud_trim_threshold_db"
	TrimKeep        = STT + ".cloud_trim_keep_ms"
	STTCommands     = STT + ".providers"
	LocalCommand    = STT + ".local_command"
	LanguageEnv     = "ICEBATH_LOCAL_STT_LANGUAGE"
	LocalCommandEnv = "ICEBATH_LOCAL_STT_COMMAND"
	// LocalRecognizer identifies the on-device speech recognition engine.
	LocalRecognizer = "local"
	// AutoRecognizer selects the first ready recognizer, preferring local engines.
	AutoRecognizer = "auto"
)

// Wake word
const (
	Wake                   = "wake_word"
	WakeEnabled            = Wake + ".enabled"
	WakeSurface            = Wake + ".surface"
	WakeInput              = Wake + ".input_device"
	WakeProvider           = Wake + ".provider"
	WakePhrase             = Wake + ".phrase"
	WakeSensitivity        = Wake + ".sensitivity"
	WakeConfirmationFrames = Wake + ".confirmation_frames"
	WakeNewSession         = Wake + ".start_new_session"
	WakeProfileRouting     = Wake + ".profile_routing"
	DefaultPhrase          = "hey icebath"
	AutoWake               = "auto"
	// AccessKeyEnv is the environment variable for the Picovoice Porcupine access key.
	AccessKeyEnv = "PORCUPINE_ACCESS_KEY"
)

// Speech setting picker identifiers.
const (
	// Microphone identifies the local audio input device picker.
	Microphone = "speech.microphone"
)

// Speech helper model task identifiers.
const (
	// AudioTags adds tone and speech tags to text before synthesis.
	AudioTags = "tts_audio_tags"
	// VoiceChat runs a faster model for spoken voice turns.
	VoiceChat = "voice_chat"
)

// Default timeouts and character limits for speech programs.
const (
	SpeakWait  = 2 * time.Minute
	HearWait   = 5 * time.Minute
	SpeakLimit = 5000
)

// DefaultFill is the target fraction of a chat app's maximum upload size per audio file.
const DefaultFill = 0.85

// Common setting keys shared across speech service sections.
const (
	MaxTextLength = "max_text_length"
	ServiceSpeed  = "speed"
	BaseURL       = "base_url"
	APIKey        = "api_key"
	ModelKey      = "model"
)
