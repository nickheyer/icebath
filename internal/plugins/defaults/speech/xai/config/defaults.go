package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "xAI", About: "Speech generation through your xAI or Grok account", Order: 60, Settings: []config.Setting{
			{Key: VoiceID, Title: "Voice", About: "xAI voice to use.", Help: "Leave empty to use the xAI default voice.", Default: "", Empty: true},
			{Key: TTSLanguage, Title: "Language", About: "Language code for speech generation.", Default: DefaultLanguage},
			{Key: Speed, Title: "Speed", About: "Speech speed multiplier.", Help: "1 is normal speed.",
				Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.7), Most: config.Num(1.5)},
			{Key: AutoSpeechTags, Title: "Speech cues", About: "Add expressive cues before speech generation.", Default: false},
			{Key: TextNormalization, Title: "Normalize", About: "Expand numbers and symbols before speech generation.", Default: false},
			{Key: Latency, Title: "Latency", About: "Trade audio quality for lower latency.", Help: "2 gives the lowest latency.",
				Default: 0, Follows: speechconfig.Latency, Least: config.Num(0), Most: config.Num(2), Advanced: true},
			{Key: TTSBaseURL, Title: "Address", About: "xAI speech API URL.",
				Help: "Grok sign-in uses a fixed URL. Otherwise, leave empty to use XAI_BASE_URL or the xAI default.", Default: "", Empty: true,
				Advanced: true},
			{Key: StreamingURL, Title: "Streaming URL", About: "API URL for streamed speech.", Default: DefaultStreaming, Advanced: true},
			{Key: SampleRate, Title: "Sample rate", About: "Output audio sample rate.", Help: "Leave empty to use the xAI default.", Default: DefaultRate,
				Empty: true, Least: config.Num(1), Counts: "Hz", Advanced: true},
			{Key: BitRate, Title: "Bitrate", About: "Output audio bitrate.", Help: "Leave empty to use the xAI default.", Default: DefaultBitRate,
				Empty: true, Least: config.Num(1), Counts: "bps", Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per xAI request.",
				Help: "Longer text is split into several requests. Leave empty to use the limit xAI states.", Default: 0, Empty: true,
				Counts: "characters", Least: config.Num(1), Advanced: true},
		}},
		{Key: STT, Parent: speechconfig.STT, Title: "xAI", About: "Transcription through your xAI or Grok account", Order: 50, Settings: []config.Setting{
			{Key: STTModel, Title: "Model", About: "xAI transcription model.", Help: "Leave empty to use the xAI default model.", Default: "",
				Empty: true},
			{Key: STTLanguage, Title: "Language", About: "Spoken language for transcription.", Default: "", Empty: true, Follows: speechconfig.Language},
			{Key: Diarize, Title: "Speakers", About: "Identify speakers in transcripts.", Default: false},
			{Key: Format, Title: "Format transcript", About: "Normalize numbers and punctuation in transcripts.", Help: "Requires a language to be set.",
				Default: true},
			{Key: STTBaseURL, Title: "Address", About: "xAI transcription API URL.",
				Help: "Grok sign-in uses a fixed URL. Otherwise, leave empty to use the API key's URL or the xAI default.", Default: "", Empty: true,
				Env: []string{STTBaseURLEnv}, Advanced: true},
		}},
	})
}
