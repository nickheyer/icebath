package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	// What an ElevenLabs key looks like.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `sk_[A-Za-z0-9_]{10,}`},
	}})
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "ElevenLabs", About: "Speech generation through ElevenLabs", Order: 30,
			Settings: []config.Setting{
				{Key: VoiceID, Title: "Voice", About: "ElevenLabs voice ID.", Help: "Leave empty to use the first voice in your account.",
					Default: "", Empty: true},
				{Key: ModelID, Title: "Model", About: "ElevenLabs speech model.",
					Help: "Leave empty to use the voice's recommended model, or the first listed speech model.", Default: "",
					Empty: true},
				{Key: StreamingModelID, Title: "Streaming model", About: "Model for streaming speech during replies.", Default: "",
					Empty: true, Follows: ModelID, Advanced: true},
				{Key: TTSBaseURL, Title: "Address", About: "ElevenLabs speech API URL.", Default: DefaultBase, Advanced: true},
				{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per ElevenLabs request.",
					Help: "Longer text is split into requests. Leave empty to use the model limit.", Default: 0, Empty: true,
					Counts: "characters", Least: config.Num(1),
					Advanced: true},
			}},
		{Key: STT, Parent: speechconfig.STT, Title: "ElevenLabs", About: "Transcription with speaker identification", Order: 60,
			Settings: []config.Setting{
				{Key: STTModelID, Title: "Model", About: "ElevenLabs transcription model.",
					Help: "Leave empty to use the first accepted model.", Default: "", Empty: true, Env: []string{STTModelEnv}},
				{Key: RealtimeModelID, Title: "Live model", About: "ElevenLabs model for live transcription.",
					Help: "Leave empty to use the first accepted model.", Default: "", Empty: true, Advanced: true},
				{Key: LanguageCode, Title: "Language", About: "Language code for transcription.", Default: "", Empty: true,
					Follows: speechconfig.Language},
				{Key: Diarize, Title: "Speakers", About: "Identify speakers in transcripts.", Default: false},
				{Key: TagAudioEvents, Title: "Sounds", About: "Label non-speech sounds in transcripts.", Default: false},
				{Key: STTBaseURL, Title: "Address", About: "ElevenLabs transcription API URL.", Default: DefaultSTTBase,
					Env: []string{STTBaseURLEnv}, Advanced: true},
			}},
	})
}
