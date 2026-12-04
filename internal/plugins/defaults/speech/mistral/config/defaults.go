package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "Mistral", About: "Multilingual speech generation through Mistral", Order: 80, Settings: []config.Setting{
			{Key: VoiceID, Title: "Voice", About: "Mistral voice ID.", Default: DefaultVoice},
			{Key: TTSModel, Title: "Model", About: "Mistral speech model.", Default: DefaultModel},
			{Key: TTSBaseURL, Title: "Address", About: "Mistral speech API URL.", Default: DefaultBase, Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per Mistral request.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}},
		{Key: STT, Parent: speechconfig.STT, Title: "Mistral", About: "Transcription through Mistral", Order: 40, Settings: []config.Setting{
			{Key: STTModel, Title: "Model", About: "Mistral transcription model.", Default: DefaultSTTModel},
			{Key: STTLanguage, Title: "Language", About: "Spoken language for transcription.", Default: "", Empty: true, Follows: speechconfig.Language},
		}},
	})
}
