package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{Key: Key, Parent: speechconfig.TTS, Title: "Piper", About: "Free voices in many languages that run on this computer",
		Order: 40, Settings: []config.Setting{
			{Key: Voice, Title: "Voice", About: "The Piper voice that speaks.",
				Help: "A voice name, downloaded on first use, or an .onnx voice file's path.", Default: DefaultVoice},
			{Key: Volume, Title: "Volume", About: "The volume Piper speaks at.", Help: "1 leaves the volume as it is.", Default: 1.0},
			{Key: LengthScale, Title: "Pace", About: "The pace Piper speaks at, higher being slower.", Help: "Empty keeps the voice's own.",
				Default: 0.0, Nullable: true, Least: config.Num(0.01)},
			{Key: NoiseScale, Title: "Variation", About: "The natural variation Piper adds to the voice.",
				Help: "Empty keeps the voice's own, and 0 turns it off.", Default: 0.0, Nullable: true, Least: config.Num(0), Advanced: true},
			{Key: NoiseWScale, Title: "Timing", About: "The variation Piper adds to the timing of words.",
				Help: "Empty keeps the voice's own, and 0 turns it off.", Default: 0.0, Nullable: true, Least: config.Num(0), Advanced: true},
			{Key: Normalize, Title: "Normalize", About: "Level out the loudness of Piper speech.", Default: true, Advanced: true},
			{Key: CUDA, Title: "GPU", About: "Run Piper on the graphics card instead of the processor.", Default: false, Advanced: true},
			{Key: SpeakerID, Title: "Speaker", About: "The number of the speaker that talks, in a voice with several speakers.", Default: 0,
				Counts: config.Plain, Least: config.Num(0), Advanced: true},
			{Key: VoicesDir, Title: "Folder", About: "The folder where Piper finds voices of yours by name.", Default: VoicesFolder,
				Path: &config.Path{Kind: config.PathFolder, InProfile: true}, Advanced: true},
			{Key: MaxTextLength, Title: "Limit", About: "The most characters one request to Piper takes.", Help: "Longer text is split into several requests.",
				Default: DefaultLimit, Counts: "characters", Least: config.Num(1), Advanced: true},
		}}})
}
