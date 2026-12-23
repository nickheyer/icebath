package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "NeuTTS", About: "Local voice cloning from an audio sample",
		Order: 110, Settings: []config.Setting{
			{Key: RefAudio, Title: "Sample", About: "Reference recording for voice cloning.", Default: SampleAudio,
				Path: &config.Path{Kind: config.PathFile, Exists: true, InProfile: true}},
			{Key: RefText, Title: "Transcript", About: "Transcript file for the reference recording.", Default: SampleText,
				Path: &config.Path{Kind: config.PathFile, Exists: true, InProfile: true}},
			{Key: Model, Title: "Model", About: "NeuTTS speech model.",
				Help: "A Hugging Face repository with a NeuTTS model. Leave empty to use the first listed model.", Default: "", Empty: true},
			{Key: Device, Title: "Device", About: "Device for speech generation.", Help: "Use cpu, cuda, or mps.", Default: DefaultDevice,
				Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per NeuTTS request.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
