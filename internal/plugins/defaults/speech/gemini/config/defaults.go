package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	geminiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/gemini/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "Google Gemini", About: "Speech generation through Gemini",
		Order: 50, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "Gemini voice to use.", Default: DefaultVoice},
			{Key: Model, Title: "Model", About: "Gemini speech model.", Default: DefaultModel},
			{Key: AudioTags, Title: "Tone cues", About: "Add tone cues before generating speech.",
				Help: "Uses a helper model. Requires a Gemini 3.1 speech model.", Default: false},
			{Key: PersonaFile, Title: "Persona", About: "Text file describing the voice and delivery.",
				Help: "Use an absolute path or a path relative to the profile folder. Include {transcript} where the spoken text belongs.", Default: "", Advanced: true},
			{Key: BaseURL, Title: "Address", About: "Gemini speech API URL.", Default: geminiconfig.BaseURL,
				Env: []string{BaseURLEnv}, Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per Gemini request, including the persona.",
				Help: "Longer text is split into several requests.", Default: DefaultLimit, Counts: "characters", Least: config.Num(1),
				Advanced: true},
		}}})
}
