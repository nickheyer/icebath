package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Audio file formats supported by speech programs.
var audioFormatList = []config.Option{
	{Value: "mp3", Title: "MP3"},
	{Value: "wav", Title: "WAV"},
	{Value: "ogg", Title: "Ogg"},
	{Value: "flac", Title: "FLAC"},
	{Value: "m4a", Title: "M4A"},
	{Value: "aac", Title: "AAC"},
	{Value: "amr", Title: "AMR"},
	{Value: "opus", Title: "Opus"},
}

// audioFormats returns the audio file formats supported by speech programs.
func audioFormats() []config.Option { return audioFormatList }

// RegisterLive defines the Live voice subsection, listing live voice services through talkers.
func RegisterLive(cfg *config.Config, talkers func(values *config.Config) []config.Option) {
	cfg.Register(config.Sections{
		{Key: Live, Parent: Voice, Title: "Live voice", About: "A voice model that talks and passes work to the agent", Order: 35,
			Settings: []config.Setting{
				{Key: LiveService, Title: "Service", About: "Service that hosts live voice sessions.", Default: AutoLive, Custom: true,
					Domain: &config.Domain{
						Domain:  "speech.live",
						Service: "icebath.speech.v1.SpeechService",
						RPCs:    []string{"Services", "Choose"},
						Label:   "Live voice",
					},
					OptionsOf: func(values *config.Config) []config.Option {
						return append([]config.Option{{Value: AutoLive, Title: "Automatic", About: "The first live voice service that is ready"}},
							talkers(values)...)
					}},
				{Key: LiveInstructions, Title: "Instructions", About: "Extra guidance added to how the live voice speaks.", Default: "", Empty: true,
					Help: "The agent still does the work. Keep it short, live voice models read few words."},
			}},
	})
}

// Register defines the Voice settings area and its Speech to text, Text to speech, and Wake word subsections.
func Register(cfg *config.Config, voices, streamers, recognizers, engines func(values *config.Config) []config.Option, apps func() []config.Option) {
	cfg.Register(config.Sections{
		{Key: Voice, Title: "Voice", About: "Talk to the agent and hear spoken replies", Group: config.GroupVoice, Order: 10, Settings: []config.Setting{
			{Key: Input, Title: "Input", About: "Talk to the agent instead of typing.",
				Help: "Press the record key to start and stop.", Default: false, Slash: "voice"},
			{Key: SpeakReplies, Title: "Speak", About: "Read replies aloud or send voice messages in chats.",
				Help:    "Reads replies aloud while focused. Chats remember /voice.",
				Default: false, Slash: "voice"},
			{Key: SpeakScope, Title: "Spoken in chats", About: "Which chat replies are read aloud.",
				Help: "Chats configured with /voice retain their chosen mode.", Default: ScopeAll,
				Options: config.Options(
					config.Option{Value: ScopeAll, Title: "Every reply", About: "Read replies to both typed and voice messages"},
					config.Option{Value: ScopeVoiceOnly, Title: "Replies to voice", About: "Read replies only to spoken messages"},
				),
				ShownWhen: &config.When{Key: SpeakReplies, Is: []string{"true"}}},
			{Key: SubmitMode, Title: "Submit", About: "Action taken with the transcript when recording stops.", Default: SubmitDirect,
				Options: config.Options(
					config.Option{Value: SubmitDirect, Title: "Send", About: "Send the transcript immediately"},
					config.Option{Value: SubmitDraft, Title: "Draft", About: "Place the transcript in the message box for editing"},
				)},
			{Key: BargeIn, Title: "Interrupt", About: "Interrupt spoken replies when you speak. Requires voice input.", Default: true},
			{Key: Beep, Title: "Beep", About: "Play a beep when a recording starts and stops.", Default: true},
			{Key: ThinkingSound, Title: "Thinking", About: "Play soft sounds while preparing a spoken reply.", Default: true},
			{Key: ChatMode, Title: "Chat style", About: "How spoken chats run in apps that offer live voice.", Default: ChainedChat,
				Options: config.Options(
					config.Option{Value: ChainedChat, Title: "Step by step", About: "Record, transcribe, reply, then speak"},
					config.Option{Value: LiveChat, Title: "Live voice", About: "A live voice model talks and hands requests to the agent"},
				)},
			{Key: StopPhrases, Title: "Phrases", About: "Standalone phrases that disable voice input.", Default: []string{"stop"},
				Split: config.SplitLines, Entry: &config.Entry{Noun: "stop phrase"}},
			{Key: BeepVolume, Title: "Volume", About: "Recording beep volume.", Default: DefaultBeepVolume, Counts: config.Share,
				Least: config.Num(0), Most: config.Num(1), Advanced: true},
			{Key: BargeInMultiplier, Title: "Loudness", About: "Voice volume required to interrupt, relative to background noise.", Default: 3.0,
				Counts: "times", Least: config.Num(1), Advanced: true},
			{Key: BargeInGrace, Title: "Delay", About: "Minimum playback time before voice interruption is allowed.", Default: 500 * time.Millisecond,
				Advanced: true},
			{Key: MaxRecording, Title: "Duration", About: "Maximum recording duration.", Default: 2 * time.Minute, Empty: true,
				Min: config.Bound(time.Second), Advanced: true},
			{Key: SilenceDuration, Title: "Silence", About: "Silence duration that ends a recording.",
				Default: DefaultSilenceSecs * time.Second, Advanced: true},
			{Key: SilenceThreshold, Title: "Threshold", About: "Loudness level below which sound counts as quiet.", Help: "Raise it in a noisy room.",
				Default: DefaultSilence, Least: config.Num(0), Most: config.Num(32767), Advanced: true},
			{Key: GPU, Title: "GPU", About: "Run local voices and wake word listeners on the GPU when supported.",
				Help: "Applies to the shared engine that local voices and listeners load, once per run of icebath.", Default: false,
				Advanced: true},
			{Key: Debug, Title: "Debug", About: "Log recording and recognition steps.", Default: false, Env: []string{DebugEnv},
				Advanced: true},
			{Key: ClientDirect, Title: "Direct", About: "Apps that may call online speech services with your API keys.",
				Help:    "Those apps receive the API key and skip icebath for speech. Local services always go through icebath.",
				Default: DirectOff, Options: config.Options(
					config.Option{Value: DirectOff, Title: "Off", About: "Every speech request goes through icebath"},
					config.Option{Value: DirectHere, Title: "This computer", About: "Apps on this computer receive your API keys"},
					config.Option{Value: DirectAnywhere, Title: "Every app", About: "Apps on other computers receive your API keys too"},
				), Advanced: true},
		}},
		{Key: STT, Title: "Speech to text", About: "Speech recognition service", Into: Voice, Order: 20, Settings: []config.Setting{
			{Key: STTEnabled, Title: "Transcribe", About: "Turn your recordings and voice messages into text.", Default: true},
			{Key: STTProvider, Title: "Service", About: "Service used for speech recognition.", Default: AutoRecognizer,
				OptionsOf: recognizers, Slash: "recognition", Custom: true,
				Domain: &config.Domain{
					Domain:  "speech.stt",
					Service: "icebath.speech.v1.SpeechService",
					RPCs:    []string{"Voice", "Services", "Choose"},
					Label:   "Speech to text",
				}},
			{Key: Language, Title: "Language", About: "Language code for speech recognition. Service-specific settings take priority.", Default: "",
				Help: "Leave empty to detect the language from speech.", Empty: true, Env: []string{LanguageEnv}},
			{Key: EchoTranscripts, Title: "Transcripts", About: "Post voice message transcripts in the chat.", Default: true},
			{Key: Streaming, Title: "Live", About: "Show live transcription when supported.", Default: false},
			{Key: Prompt, Title: "Hint", About: "Names and terms to help recognition spell them correctly.",
				Help: "Some services ignore the hint.", Default: "", Empty: true},
			{Key: TrimSilence, Title: "Trim", About: "Trim silence from recordings before sending to an online service.", Default: true, Advanced: true},
			{Key: TrimThreshold, Title: "Level", About: "Loudness level below which sound counts as silence when trimming.", Default: -40,
				Counts: "dB", Advanced: true},
			{Key: TrimKeep, Title: "Padding", About: "Silence to preserve around speech after trimming.", Default: 300 * time.Millisecond,
				Unit: time.Millisecond, Min: config.Bound(0), Advanced: true},
			{Key: STTCommands, Title: "Programs", About: "Custom speech recognition programs.",
				Help: "Programs can also be configured directly under stt.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "speech.stt",
					Service: "icebath.speech.v1.SpeechService",
					RPCs:    []string{"Services", "AddProgram", "ChangeProgram", "RemoveProgram"},
					Label:   "Speech to text",
				},
				Entry: &config.Entry{Noun: "program", Name: "Name", Fields: []config.Setting{
					{Key: "command", Title: "Command", About: "The shell command run for each recording.",
						Help:    "Placeholders: {input_path}, {output_path}, {output_dir}, {format}, {language}, {model}. Values pass via environment variables, also named ICEBATH_<NAME> for nested shells.",
						Default: "", Need: true},
					{Key: "output_format", Title: "Format", About: "Output text format.", Default: "txt", Options: config.Options(
						config.Option{Value: "txt", Title: "Plain text", About: "A .txt file"},
						config.Option{Value: "json", Title: "JSON", About: "A JSON document"},
						config.Option{Value: "srt", Title: "SRT", About: "SubRip subtitles"},
						config.Option{Value: "vtt", Title: "VTT", About: "WebVTT subtitles"},
					)},
					{Key: "language", Title: "Language", About: "Language code passed to the command.", Default: "", Empty: true,
						Follows: Language},
					{Key: "model", Title: "Model", About: "Model name passed to the command.", Default: "", Empty: true},
					{Key: "timeout", Title: "Timeout", About: "Time the command may run without output.",
						Help: "A command that keeps printing still stops after ten times this limit.", Default: HearWait,
						Min: config.Bound(time.Second)},
					{Key: "normalize", Title: "Convert", About: "Convert recordings to 16 kHz mono before running the command.", Default: false},
					{Key: "env_passthrough", Title: "Variables", About: "Environment variables available to the command.", Default: []string{},
						Entry: &config.Entry{Noun: "variable"}},
				}}},
			{Key: LocalCommand, Title: "Command", About: "Speech recognition command for Local command.",
				Help: "Available options: {input_path}, {output_dir}, {language}, {model}.", Default: "",
				Empty: true, Env: []string{LocalCommandEnv}, Advanced: true},
		}},
		{Key: TTS, Title: "Text to speech", About: "Voice that reads replies aloud", Into: Voice, Order: 30, Settings: []config.Setting{
			{Key: TTSProvider, Title: "Service", About: "Service used to read replies aloud.", Default: AutoVoice, OptionsOf: voices, Slash: "speech",
				Custom: true,
				Domain: &config.Domain{
					Domain:  "speech.tts",
					Service: "icebath.speech.v1.SpeechService",
					RPCs:    []string{"Voice", "Services", "Choose"},
					Label:   "Text to speech",
				}},
			{Key: Speed, Title: "Speed", About: "Default speech speed.",
				Help:    "1 is normal. Leave empty to use each service's default.",
				Default: 0.0, Empty: true, Least: config.Num(0.1)},
			{Key: TTSCommands, Title: "Programs", About: "Custom speech synthesis programs.",
				Help: "Programs can also be configured directly under tts.", Default: map[string]any{}, Custom: true,
				Domain: &config.Domain{
					Domain:  "speech.tts",
					Service: "icebath.speech.v1.SpeechService",
					RPCs:    []string{"Services", "AddProgram", "ChangeProgram", "RemoveProgram"},
					Label:   "Text to speech",
				},
				Entry: &config.Entry{Noun: "program", Name: "Name", Fields: []config.Setting{
					{Key: "command", Title: "Command", About: "The shell command run for each piece of text.",
						Help:    "Placeholders: {input_path}, {text_path}, {output_path}, {format}, {voice}, {model}, {speed}. Values pass via environment variables, also named ICEBATH_<NAME> for nested shells.",
						Default: "", Need: true},
					{Key: "output_format", Title: "Format", About: "Output audio format.", Default: "", Empty: true,
						Follows: OutputFormat, Options: audioFormats},
					{Key: "voice", Title: "Voice", About: "Voice name passed to the command.", Default: "", Empty: true, Follows: PluginVoice},
					{Key: "model", Title: "Model", About: "Model name passed to the command.", Default: "", Empty: true, Follows: PluginModel},
					{Key: "speed", Title: "Speed", About: "Speech speed passed to the command.", Help: "1 is normal speed.", Default: 0.0, Empty: true,
						Follows: Speed, Least: config.Num(0.1)},
					{Key: "timeout", Title: "Timeout", About: "Time the command may run without output.",
						Help: "A command that keeps printing still stops after ten times this limit.", Default: SpeakWait,
						Min: config.Bound(time.Second)},
					{Key: "voice_compatible", Title: "Bubbles", About: "Send the audio as a voice message in chat apps that show them.", Default: false},
					{Key: "max_text_length", Title: "Limit", About: "Maximum characters per speech command.",
						Help: "Longer text is split into several runs.", Default: SpeakLimit, Counts: "characters", Least: config.Num(1)},
					{Key: "env_passthrough", Title: "Variables", About: "Environment variables available to the command.", Default: []string{},
						Entry: &config.Entry{Noun: "variable"}},
					{Key: "warm_command", Title: "Warmup", About: "Command to prepare speech synthesis.", Default: "", Empty: true},
					{Key: "release_command", Title: "Release", About: "Command to release speech resources.", Default: "", Empty: true},
				}}},
			{Key: PluginVoice, Title: "Default voice", About: "Voice used when a program does not specify one.", Default: "", Empty: true},
			{Key: PluginModel, Title: "Default model", About: "Model used when a program does not specify one.", Default: "", Empty: true},
			{Key: OutputFormat, Title: "Default format", About: "Audio format used when a program does not specify one.", Default: "mp3",
				Options: audioFormats},
			{Key: StreamingProvider, Title: "Live", About: "Service for streaming speech during a reply.", Default: "",
				Empty: true, Follows: TTSProvider, OptionsOf: func(values *config.Config) []config.Option {
					return append([]config.Option{{Value: AutoStreaming, Title: "Automatic", About: "Try services that support streaming speech in order"}},
						streamers(values)...)
				}},
			{Key: StreamingMinLen, Title: "Chunk", About: "Minimum characters per streaming speech chunk.", Default: 20,
				Counts: "characters", Least: config.Num(1), Advanced: true},
			{Key: Latency, Title: "Latency", About: "Trade audio quality for lower streaming latency.", Help: "Services that offer a latency choice use it. 2 starts soonest.",
				Default: 0, Least: config.Num(0), Most: config.Num(2), Advanced: true},
			{Key: KeepWarm, Title: "Linger", About: "How long a local voice stays loaded after use.", Default: time.Minute,
				Advanced: true},
			{Key: Delivery, Title: "Uploads", About: "Maximum audio file size per chat app.",
				Help: "Longer speech is sent as several files.", Default: map[string]any{}, Advanced: true,
				Entry: &config.Entry{Noun: "chat app", Name: "App", Names: apps, Fields: []config.Setting{
					{Key: "max_file_bytes", Title: "Size", About: "Maximum audio file size.", Help: "Leave empty to use the chat app's limit.",
						Default: 0, Empty: true, Counts: config.Bytes, Least: config.Num(1)},
					{Key: "safety_ratio", Title: "Fill", About: "Fraction of the file size limit to fill before starting another file.",
						Default: DefaultFill, Counts: config.Share, Least: config.Num(0.01), Most: config.Num(1)},
				}}},
		}},
		{Key: Wake, Title: "Wake word", About: "Say a phrase to start talking, hands-free", Into: Voice, Order: 40, Settings: []config.Setting{
			{Key: WakeEnabled, Title: "Listen", About: "Start a recording when you say the wake phrase.", Default: false, Slash: "wake"},
			{Key: WakePhrase, Title: "Phrase", About: "Spoken phrase that starts a recording.",
				Help: "Defaults to hey icebath, or hey followed by the profile name when profile routing is enabled.", Default: "", Empty: true,
				Custom: true,
				Domain: &config.Domain{
					Domain:  "speech.wake",
					Service: "icebath.speech.v1.SpeechService",
					RPCs:    []string{"Voice", "WakeStatus", "SetWake"},
					Label:   "Wake word",
				}},
			{Key: WakeProvider, Title: "Listener", About: "Wake word detection engine.", Default: AutoWake, OptionsOf: engines, Custom: true,
				Domain: &config.Domain{
					Domain:  "speech.wake",
					Service: "icebath.speech.v1.SpeechService",
					RPCs:    []string{"Voice", "WakeStatus", "SetWake"},
					Label:   "Wake word",
				}},
			{Key: WakeSensitivity, Title: "Sensitivity", About: "How easily the wake phrase triggers.", Default: 0.6,
				Help: "Higher sensitivity detects more wake phrases but may trigger on other sounds.", Least: config.Num(0), Most: config.Num(1)},
			{Key: WakeNewSession, Title: "New", About: "Start a new session for each wake phrase.",
				Default: true},
			{Key: WakeProfileRouting, Title: "Routing", About: "Route speech to the profile specified in the wake phrase.",
				Default: true},
			{Key: WakeSurface, Title: "Place", About: "Where icebath listens for the wake phrase.", Default: AutoWake, Options: config.Options(
				config.Option{Value: AutoWake, Title: "Anywhere", About: "Whichever part of icebath starts listening first"},
				config.Option{Value: "cli", Title: "Command line", About: "Only sessions run from the command line"},
				config.Option{Value: "tui", Title: "Terminal app", About: "Only the terminal app"},
				config.Option{Value: "gui", Title: "Desktop app", About: "Only the desktop app"},
			)},
			{Key: WakeInput, Title: "Microphone", About: "Microphone used for wake word detection.", Default: "", Empty: true, Picks: Microphone,
				Help: "Leave empty to use the default microphone."},
			{Key: WakeCapture, Title: "Audio from", About: "Where the desktop app listener hears audio.", Default: AutoWake,
				Help: "Automatic uses the local microphone when available, or the app microphone otherwise.", Options: config.Options(
					config.Option{Value: AutoWake, Title: "Automatic", About: "Local microphone when available, otherwise the app"},
					config.Option{Value: CaptureLocal, Title: "Local machine", About: "Local microphone on the host running icebath"},
					config.Option{Value: CaptureClient, Title: "The app", About: "App microphone streamed to icebath"},
				), Advanced: true},
			{Key: WakeConfirmationFrames, Title: "Checks", About: "Consecutive detections required to accept the wake phrase.", Default: 3,
				Counts: "checks", Least: config.Num(1), Most: config.Num(10), Advanced: true},
		}},
	})
}
