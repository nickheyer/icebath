package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "Piper", About: "Free, local speech generation in multiple languages",
		Order: 40, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "Piper voice to use.",
				Help: "Pick a listed voice to download on first use, or enter a path to an .onnx voice file. Leave empty to use the first listed voice " +
					"in your language.", Default: "", Empty: true},
			{Key: Volume, Title: "Volume", About: "Speech volume multiplier.", Help: "1 is original volume.", Default: 1.0},
			{Key: LengthScale, Title: "Pace", About: "Speech duration multiplier. Higher values slow speech.", Help: "Leave empty to use the voice default.",
				Default: 0.0, Nullable: true, Least: config.Num(0.01)},
			{Key: NoiseScale, Title: "Variation", About: "Amount of natural voice variation.",
				Help: "Leave empty for the voice default. Set 0 to disable.", Default: 0.0, Nullable: true, Least: config.Num(0), Advanced: true},
			{Key: NoiseWScale, Title: "Timing", About: "Variation in word timing.",
				Help: "Leave empty for the voice default. Set 0 to disable.", Default: 0.0, Nullable: true, Least: config.Num(0), Advanced: true},
			{Key: Normalize, Title: "Normalize", About: "Normalize speech volume.", Default: true, Advanced: true},
			{Key: CUDA, Title: "GPU", About: "Use the GPU for speech generation.", Default: false, Advanced: true},
			{Key: SpeakerID, Title: "Speaker", About: "Speaker ID for voices with multiple speakers.", Default: 0,
				Counts: config.Plain, Least: config.Num(0), Advanced: true},
			{Key: VoicesDir, Title: "Folder", About: "Folder for custom voices, looked up by name.", Default: VoicesFolder,
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per Piper request.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
