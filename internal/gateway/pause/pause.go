package pause

import (
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/pause"
)

type held struct{}

// Register registers the chat message pause hold and wires pause state checks into the gateway.
// While paused, non-command messages are dropped and each chat receives one notice per pause.
func Register(host *pause.Pause, gw *gateway.Gateway) {
	host.Register(held{})
	gw.Holding(func(profile string) (string, time.Time) {
		if stop, ok := host.Paused(profile); ok {
			return stop.Notice(), stop.At
		}
		return "", time.Time{}
	})
}

func (held) Holds(*config.Config) []pause.Hold {
	return []pause.Hold{{Title: "Chat app messages", Waiting: -1,
		Resume: "Regular messages are dropped and each chat receives one notice. Commands such as " +
			"/unpause and replies to agent prompts still work."}}
}
