package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	deepinfraconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "DeepInfra", About: "Speech generation through DeepInfra", Order: 90,
			Settings: []config.Setting{
				{Key: Voice, Title: "Voice", About: "DeepInfra voice to use.", Help: "Leave empty to use the model's default voice.", Default: "",
					Empty: true},
				{Key: TTSModel, Title: "Model", About: "DeepInfra speech model.", Help: "Leave empty to use the first speech model DeepInfra lists.",
					Default: "", Empty: true},
				{Key: Speed, Title: "Speed", About: "Speech speed multiplier.", Help: "1 is normal speed.",
					Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.25), Most: config.Num(4)},
				{Key: TTSBaseURL, Title: "Address", About: "DeepInfra speech API URL.", Default: deepinfraconfig.BaseURL,
					Env: []string{BaseURLEnv}, Advanced: true},
				{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per DeepInfra request.",
					Help: "Longer text is split into several requests. Leave empty to use the model's limit.", Default: 0, Empty: true,
					Counts: "characters", Least: config.Num(1), Advanced: true},
				{Key: Language, Title: "Language", About: "Language hint for speech models that take one.", Default: "", Empty: true,
					Advanced: true},
				{Key: Consent, Title: "Consent", About: "Consent statement for custom cloned voices.", Default: "", Empty: true,
					Advanced: true},
			}},
		{Key: STT, Parent: speechconfig.STT, Title: "DeepInfra", About: "Transcription through DeepInfra", Order: 70,
			Settings: []config.Setting{
				{Key: STTModel, Title: "Model", About: "DeepInfra transcription model.",
					Help: "Leave empty to use the first transcription model DeepInfra lists.", Default: "", Empty: true},
				{Key: STTBaseURL, Title: "Address", About: "DeepInfra transcription API URL.", Default: deepinfraconfig.BaseURL,
					Env: []string{BaseURLEnv}, Advanced: true},
				{Key: MaxRetries, Title: "Retries", About: "Maximum retries for failed requests.", Default: 1, Counts: "retries",
					Least: config.Num(0), Advanced: true},
				{Key: Timeout, Title: "Timeout", About: "Maximum request duration.", Default: 60, Counts: "seconds", Least: config.Num(1),
					Advanced: true},
			}},
	})
}
