package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "xAI", About: "Grok's voices, with an xAI API key or a Grok sign-in", Order: 60, Settings: []config.Setting{
			{Key: VoiceID, Title: "Voice", About: "The xAI voice that speaks.", Default: DefaultVoice},
			{Key: TTSLanguage, Title: "Language", About: "The language code xAI speaks in.", Default: DefaultLanguage},
			{Key: Speed, Title: "Speed", About: "The speed the xAI voice speaks at.", Help: "1 is normal speed.",
				Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.7), Most: config.Num(1.5)},
			{Key: AutoSpeechTags, Title: "Tags", About: "Add expressive speech tags to the text before xAI speaks it.", Default: false},
			{Key: TextNormalization, Title: "Normalize", About: "Have xAI spell out numbers and symbols before it speaks.", Default: false},
			{Key: Latency, Title: "Latency", About: "The sound quality xAI gives up to start sooner.", Help: "2 starts soonest.",
				Default: 0, Follows: speechconfig.Latency, Least: config.Num(0), Most: config.Num(2), Advanced: true},
			{Key: TTSBaseURL, Title: "Address", About: "The address xAI speech requests go to.",
				Help: "A Grok sign-in always uses its own address. Empty takes XAI_BASE_URL, else xAI's address.", Default: "", Empty: true,
				Advanced: true},
			{Key: StreamingURL, Title: "Live", About: "The address of xAI speech that plays as it arrives.", Default: DefaultStreaming, Advanced: true},
			{Key: SampleRate, Title: "Rate", About: "The sample rate of xAI speech.", Help: "Empty leaves it to xAI.", Default: DefaultRate,
				Empty: true, Least: config.Num(1), Counts: "Hz", Advanced: true},
			{Key: BitRate, Title: "Bitrate", About: "The audio quality of xAI speech.", Help: "Empty leaves it to xAI.", Default: DefaultBitRate,
				Empty: true, Least: config.Num(1), Counts: "bps", Advanced: true},
			{Key: MaxTextLength, Title: "Limit", About: "The most characters one request to xAI takes.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}},
		{Key: STT, Parent: speechconfig.STT, Title: "xAI", About: "Speech to text from Grok, with an xAI API key or sign-in", Order: 50, Settings: []config.Setting{
			{Key: STTModel, Title: "Model", About: "The xAI model that turns speech into text.", Default: DefaultSTTModel},
			{Key: STTLanguage, Title: "Language", About: "The language of what you say.", Default: "", Empty: true, Follows: speechconfig.Language},
			{Key: Diarize, Title: "Speakers", About: "Mark who is speaking in transcripts.", Default: false},
			{Key: Format, Title: "Tidy", About: "Have xAI tidy numbers and punctuation in transcripts.", Help: "Tidying happens only when a language is set.",
				Default: true},
			{Key: STTBaseURL, Title: "Address", About: "The address xAI speech to text requests go to.",
				Help: "A Grok sign-in always uses its own address. Empty takes the key's address, else xAI's.", Default: "", Empty: true,
				Env: []string{STTBaseURLEnv}, Advanced: true},
		}},
	})
}
