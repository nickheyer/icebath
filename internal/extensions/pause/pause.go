package pause

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/pause"
)

type held struct{}

// Register registers the extension request pause hold and pause-state callback.
func Register(host *pause.Pause, ex *extensions.Extensions) {
	host.Register(held{})
	ex.Pausing(func(profile string) (string, bool) {
		if stop, ok := host.Paused(profile); ok {
			return stop.Notice(), true
		}
		return "", false
	})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Extension requests", Waiting: -1,
		Resume: "Blocks extension requests that start work (session messages, subagents, or model and tool calls). " +
			"Status queries and user prompts still work."}}
}
