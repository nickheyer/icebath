package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "MiniMax", About: "Speech generation with emotion and pitch controls",
		Order: 70, Settings: []config.Setting{
			{Key: VoiceID, Title: "Voice", About: "MiniMax voice ID.", Help: "Leave empty to use the first voice MiniMax lists for your account.",
				Default: "", Empty: true},
			{Key: Model, Title: "Model", About: "MiniMax speech model.", Help: "Leave empty to use the first model MiniMax accepts.",
				Default: "", Empty: true},
			{Key: Emotion, Title: "Emotion", About: "Emotion for generated speech.", Help: "Leave empty to let the model choose.",
				Default: "", Empty: true},
			{Key: Speed, Title: "Speed", About: "Speech speed multiplier.", Help: "1 is normal speed.",
				Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.1)},
			{Key: Volume, Title: "Volume", About: "Speech volume multiplier.", Help: "1 is normal volume.", Default: 1.0},
			{Key: Pitch, Title: "Pitch", About: "Pitch adjustment in steps.", Default: 0,
				Least: config.Num(-12), Most: config.Num(12)},
			{Key: Region, Title: "Region", About: "MiniMax service region for your API key.", Help: "Leave empty to choose based on available API keys.",
				Default: "", Empty: true,
				Options: config.Options(
					config.Option{Value: "global", Title: "Global", About: "The international service"},
					config.Option{Value: "cn", Title: "China", About: "The mainland China service"},
				), Advanced: true},
			{Key: GroupID, Title: "Group", About: "MiniMax account group ID.", Help: "Leave empty to use MINIMAX_GROUP_ID.", Default: "",
				Empty: true, Advanced: true},
			{Key: BaseURL, Title: "Address", About: "MiniMax speech API URL.", Help: "Leave empty to use the selected region's URL.",
				Default: "", Empty: true, Advanced: true},
			{Key: SampleRate, Title: "Sample rate", About: "Output audio sample rate.", Default: 32000, Counts: "Hz", Advanced: true},
			{Key: Bitrate, Title: "Bitrate", About: "Output audio bitrate.", Default: 128000, Counts: "bps", Advanced: true},
			{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per MiniMax request.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
