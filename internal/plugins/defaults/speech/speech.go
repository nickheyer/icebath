package speech

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/commands"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/deepinfra"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/edge"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/elevenlabs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/fasterwhisper"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/gemini"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/groq"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/kittentts"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/minimax"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/mistral"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/neutts"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openai"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openwakeword"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/piper"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/porcupine"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/whispercpp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/xai"
)

// Register registers built-in TTS providers, STT recognizers, and wake engines in priority order
// before gateway integrations so custom providers under tts.providers or stt.providers cannot shadow built-ins.
func Register(registries *plugins.Registries) {
	edge.Register(registries)
	elevenlabs.Register(registries)
	openai.Register(registries)
	minimax.Register(registries)
	xai.Register(registries)
	mistral.Register(registries)
	gemini.Register(registries)
	deepinfra.Register(registries)
	neutts.Register(registries)
	kittentts.Register(registries)
	piper.Register(registries)
	fasterwhisper.Register(registries)
	whispercpp.Register(registries)
	groq.Register(registries)
	commands.Register(registries)
	openwakeword.Register(registries)
	sherpa.Register(registries)
	porcupine.Register(registries)
	// Register gateway integrations after speech providers and wake engines are registered.
	gateway.Register(registries)
}
