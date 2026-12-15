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
	ClientDirect       = Voice + ".client_direct"
	ChatMode           = Voice + ".chat_mode"
	DebugEnv           = "ICEBATH_VOICE_DEBUG"
	SubmitDirect       = "direct"
	SubmitDraft        = "draft"
	ScopeAll           = "all"
	ScopeVoiceOnly     = "voice_only"
	DefaultSilence     = 200
	DefaultSilenceSecs = 3.0
	DefaultBeepVolume  = 0.3
	// ChainedChat records, transcribes, replies, and speaks one step after another.
	ChainedChat = "chained"
	// LiveChat lets a live voice model talk with the user and hand each request to the agent.
	LiveChat = "live"
)

// GPU runs the shared local speech engine, which local voices and wake word listeners load, on the GPU.
const GPU = Voice + ".gpu"

// Values of ClientDirect: which apps may receive the profile's own API keys to call online speech services themselves.
const (
	// DirectOff relays every speech request through icebath, so no API key leaves the server.
	DirectOff = "off"
	// DirectHere hands keys only to apps on the computer running icebath.
	DirectHere = "local"
	// DirectAnywhere also hands keys to apps on other computers.
	DirectAnywhere = "all"
)

// Live voice
const (
	Live             = Voice + ".live"
	LiveService      = Live + ".service"
	LiveInstructions = Live + ".instructions"
	// AutoLive picks the first live voice service that is ready.
	AutoLive = "auto"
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
	// AutoVoice reads replies aloud with the first ready voice, preferring the ones that run on this computer.
	AutoVoice = "auto"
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
	WakeCapture            = Wake + ".capture"
	DefaultPhrase          = "hey icebath"
	AutoWake               = "auto"
	// CaptureLocal reads the microphone of the computer running icebath; CaptureClient reads PCM a remote app streams in.
	CaptureLocal  = "local"
	CaptureClient = "client"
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
