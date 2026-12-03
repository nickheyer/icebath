package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	deepinfraconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/deepinfra/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "DeepInfra", About: "Open voice models hosted by DeepInfra, with an API key", Order: 90,
			Settings: []config.Setting{
				{Key: Voice, Title: "Voice", About: "The DeepInfra voice that speaks.", Default: DefaultVoice},
				{Key: TTSModel, Title: "Model", About: "The DeepInfra model that speaks.", Help: "Empty takes the first model DeepInfra lists.",
					Default: "", Empty: true},
				{Key: Speed, Title: "Speed", About: "The speed the DeepInfra voice speaks at.", Help: "1 is normal speed.",
					Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.25), Most: config.Num(4)},
				{Key: TTSBaseURL, Title: "Address", About: "The address DeepInfra speech requests go to.", Default: deepinfraconfig.BaseURL,
					Env: []string{BaseURLEnv}, Advanced: true},
				{Key: MaxTextLength, Title: "Limit", About: "The most characters one request to DeepInfra takes.",
					Help: "Longer text is split into several requests.", Default: DefaultLimit, Counts: "characters", Least: config.Num(1),
					Advanced: true},
			}},
		{Key: STT, Parent: speechconfig.STT, Title: "DeepInfra", About: "Open speech to text models hosted by DeepInfra", Order: 70,
			Settings: []config.Setting{
				{Key: STTModel, Title: "Model", About: "The DeepInfra model that turns speech into text.",
					Help: "Empty takes the first model DeepInfra lists.", Default: "", Empty: true},
				{Key: STTBaseURL, Title: "Address", About: "The address DeepInfra speech to text requests go to.", Default: deepinfraconfig.BaseURL,
					Env: []string{BaseURLEnv}, Advanced: true},
			}},
	})
}
