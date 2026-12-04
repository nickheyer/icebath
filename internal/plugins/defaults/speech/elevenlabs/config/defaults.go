package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "ElevenLabs", About: "Speech generation through ElevenLabs", Order: 30,
			Settings: []config.Setting{
				{Key: VoiceID, Title: "Voice", About: "ElevenLabs voice ID.", Default: DefaultVoice},
				{Key: ModelID, Title: "Model", About: "ElevenLabs speech model.", Default: DefaultModel},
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
				{Key: STTModelID, Title: "Model", About: "ElevenLabs transcription model.", Default: DefaultSTTModel, Env: []string{STTModelEnv}},
				{Key: LanguageCode, Title: "Language", About: "Language code for transcription.", Default: "", Empty: true,
					Follows: speechconfig.Language},
				{Key: Diarize, Title: "Speakers", About: "Identify speakers in transcripts.", Default: false},
				{Key: TagAudioEvents, Title: "Sounds", About: "Label non-speech sounds in transcripts.", Default: false},
				{Key: STTBaseURL, Title: "Address", About: "ElevenLabs transcription API URL.", Default: DefaultSTTBase,
					Env: []string{STTBaseURLEnv}, Advanced: true},
			}},
	})
}
