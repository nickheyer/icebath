package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "Google Gemini", About: "Speech generation through Gemini",
		Order: 50, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "Gemini voice to use.", Help: "Leave empty to let Gemini choose.", Default: "", Empty: true},
			{Key: Model, Title: "Model", About: "Gemini speech model.",
				Help: "Leave empty to use the first listed model that has returned speech on this profile.", Default: "", Empty: true},
			{Key: AudioTags, Title: "Tone cues", About: "Add tone cues before generating speech.",
				Help: "Uses a helper model. A speech model that does not accept the cues gets the plain text.", Default: false},
			{Key: PersonaFile, Title: "Persona", About: "Text file describing the voice and delivery.",
				Help: "Use an absolute path or a path relative to the profile folder. Include {transcript} where the spoken text belongs.", Default: "", Advanced: true},
			{Key: BaseURL, Title: "Address", About: "Gemini speech API URL.", Default: googleconfig.BaseURL,
				Env: []string{BaseURLEnv}, Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per Gemini request, including the persona.",
				Help: "Longer text is split into several requests. Leave empty to use the model's input limit.", Default: 0, Empty: true,
				Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
