package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaiapi/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{Key: TTS, Parent: speechconfig.TTS, Title: "OpenAI", About: "Speech generation through OpenAI-compatible services", Order: 20,
			Settings: []config.Setting{
				{Key: TTSVoice, Title: "Voice", About: "OpenAI voice to use.",
					Help: "Leave empty to use the service's default voice. A voice the service refuses shows its accepted voices here.", Default: "",
					Empty: true},
				{Key: TTSModel, Title: "Model", About: "OpenAI speech model.", Help: "Leave empty to use the first model the service accepts.",
					Default: "", Empty: true},
				{Key: Speed, Title: "Speed", About: "Speech speed multiplier.", Help: "1 is normal speed.",
					Default: 0.0, Empty: true, Follows: speechconfig.Speed, Least: config.Num(0.25), Most: config.Num(4)},
				{Key: TTSBaseURL, Title: "Address", About: "OpenAI or compatible speech API URL.",
					Default: openaiconfig.BaseURL, Advanced: true},
				{Key: TTSLanguage, Title: "Language", About: "Language hint for compatible speech services.", Help: "Also sent to DeepInfra.",
					Default: "", Advanced: true},
				{Key: ConsentAttestation, Title: "Consent", About: "Consent statement for custom cloned voices.",
					Help: "Also sent to DeepInfra.", Default: "", Advanced: true},
				{Key: PCMSampleRate, Title: "Sample rate", About: "Sample rate for streamed speech.",
					Help: "A server-reported sample rate takes precedence.", Default: DefaultRate, Counts: "Hz", Advanced: true},
				{Key: MaxTextLength, Title: "Text limit", About: "Maximum characters per OpenAI request.",
					Help: "Longer text is split into several requests. Leave empty to use the limit the service states.", Default: 0, Empty: true,
					Counts: "characters", Least: config.Num(1), Advanced: true},
			}},
		{Key: STT, Parent: speechconfig.STT, Title: "OpenAI", About: "Transcription through OpenAI-compatible services", Order: 30,
			Settings: []config.Setting{
				{Key: STTModel, Title: "Model", About: "OpenAI transcription model.", Help: "Leave empty to use the first model the service accepts.",
					Default: "", Empty: true, Env: []string{ModelEnv}},
				{Key: STTLanguage, Title: "Language", About: "Spoken language for transcription.", Default: "", Empty: true,
					Follows: speechconfig.Language},
				{Key: StreamingModel, Title: "Streaming model", About: "Model for live transcription.",
					Help: "Leave empty to use the first model the service accepts.", Default: "", Empty: true, Advanced: true},
				{Key: STTBaseURL, Title: "Address", About: "OpenAI or compatible transcription API URL.",
					Help:    "Your default OpenAI key is sent only if " + BaseURLEnv + " sets this URL. Private addresses do not require a key.",
					Default: openaiconfig.BaseURL, Env: []string{BaseURLEnv}, Advanced: true},
				{Key: MaxRetries, Title: "Retries", About: "Maximum retries for failed requests.", Help: "Also applies to Groq and DeepInfra.", Default: 1,
					Counts: "retries", Least: config.Num(0), Advanced: true},
				{Key: Timeout, Title: "Timeout", About: "Maximum request duration.", Help: "Also applies to Groq and DeepInfra.",
					Default: 60, Counts: "seconds", Least: config.Num(1), Advanced: true},
			}},
	})
}
