package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.STT, Title: "faster-whisper", About: "Local, private speech recognition",
		Order: 10, Settings: []config.Setting{
			{Key: Model, Title: "Model", About: "faster-whisper model.",
				Help: "A model from faster-whisper's own list or a Hugging Face repository. Leave empty to use the first listed model that fits the " +
					"language.", Default: "", Empty: true},
			{Key: Language, Title: "Language", About: "Spoken language for transcription.", Help: "Also used by Local command.",
				Default: "", Empty: true, Follows: speechconfig.Language},
			{Key: InitialPrompt, Title: "Hint", About: "Names and terminology to improve transcription accuracy.", Default: "",
				Empty: true, Follows: speechconfig.Prompt},
			{Key: VAD, Title: "Skip silence", About: "Detect and skip silence before transcription.", Default: true, Advanced: true},
			{Key: VADMinSilence, Title: "Silence threshold", About: "Minimum silence duration between speech segments.", Default: 500, Counts: "milliseconds",
				Advanced: true},
			{Key: Device, Title: "Device", About: "Device for speech recognition.", Help: "auto selects a supported GPU when available.",
				Default: "auto", Advanced: true},
			{Key: ComputeType, Title: "Precision", About: "Numeric precision for speech recognition.", Help: "auto chooses based on the device.",
				Default: "auto", Advanced: true},
			{Key: NoSpeech, Title: "Silence probability", About: "No-speech probability above which a clip is treated as silence.",
				Default: 0.6, Counts: config.Share, Least: config.Num(0), Most: config.Num(1), Advanced: true},
			{Key: Logprob, Title: "Confidence", About: "Average confidence threshold for retrying transcription and dropping silent segments.",
				Default: -1.0, Most: config.Num(0), Advanced: true},
			{Key: UnloadIdle, Title: "Idle timeout", About: "Unload the model after this much inactivity.", Default: 0, Empty: true,
				Counts: "seconds", Least: config.Num(1), Advanced: true},
		}}})
}
