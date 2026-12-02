package pause

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Registers what the extensions hold while icebath is paused, and hands the extensions host the stop: a request of an extension that starts
// work, such as a message to a session, a subagent or a call of a model or a tool, is refused with what the stop says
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
	return []pause.Hold{{Title: "Requests of extensions", Waiting: -1,
		Resume: "What an extension asks that starts work, such as a message to a session, a subagent or a call of a model or a tool, is " +
			"refused. Its questions to you and its look at what runs go through."}}
}
