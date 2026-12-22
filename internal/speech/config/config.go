package config

import "time"

// Spoken reply, voice mode and turn-taking settings.
const (
	Voice              = "voice"
	SpeakReplies       = Voice + ".speak_replies"
	SpeakScope         = Voice + ".speak_scope"
	BargeIn            = Voice + ".barge_in"
	BargeInGrace       = Voice + ".barge_in_grace_seconds"
	BargeInMultiplier  = Voice + ".barge_in_threshold_multiplier"
	MaxRecording       = Voice + ".max_recording_seconds"
	SilenceDuration    = Voice + ".silence_duration"
	SilenceThreshold   = Voice + ".silence_threshold"
	StopPhrases        = Voice + ".stop_phrases"
	HandsFree          = Voice + ".hands_free"
	SilentLimit        = Voice + ".silent_limit"
	ClientDirect       = Voice + ".client_direct"
	ChatMode           = Voice + ".chat_mode"
	ScopeAll           = "all"
	ScopeVoiceOnly     = "voice_only"
	DefaultSilence     = 200
	DefaultSilenceSecs = 3.0
	DefaultSilentLimit = 3
	// ChainedChat records, transcribes, replies, and speaks one step after another.
	ChainedChat = "chained"
	// LiveChat lets a live voice model talk with the user and hand each request to the agent.
	LiveChat = "live"
)

// GPU runs the shared local speech engine, which local voices and wake word listeners load, on the GPU.
const GPU = Voice + ".gpu"

// Voice mode on the microphone and speakers of the computer running icebath, with no client.
const (
	Here          = Voice + ".here"
	HereEnabled   = Here + ".enabled"
	HereTrigger   = Here + ".trigger"
	HereSession   = Here + ".session"
	HereInput     = Here + ".input_device"
	HereOutput    = Here + ".output_device"
	HereCues      = Here + ".cues"
	HereThinking  = Here + ".thinking"
	HereCueVolume = Here + ".cue_volume"
	// HereWake listens after the wake phrase, HereOpen listens again after each reply, and HerePush listens when a client pushes a
	// begin control.
	HereWake = "wake"
	HereOpen = "open"
	HerePush = "push"
	// HereAuto starts a new session when wake_word.start_new_session says so, HereNew starts one for every wake phrase, and HereLast
	// keeps talking in the last session. Any other value of HereSession is a session ID.
	HereAuto = "auto"
	HereNew  = "new"
	HereLast = "last"
	// HerePlace is the value of wake_word.surface that keeps the wake-word listener for voice mode on this computer.
	HerePlace = "here"
	// DefaultCueVolume is the volume of the tones voice mode on this computer plays.
	DefaultCueVolume = 0.3
)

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
	// CaptureLocal reads the microphone of the computer running icebath, and CaptureClient reads PCM a client streams in.
	CaptureLocal  = "local"
	CaptureClient = "client"
)

// Speech setting picker identifiers.
const (
	// Microphone identifies the picker of the microphones of the computer running icebath.
	Microphone = "speech.microphone"
	// Speaker identifies the picker of the speakers of the computer running icebath.
	Speaker = "speech.speaker"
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
