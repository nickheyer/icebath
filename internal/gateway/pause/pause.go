package pause

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/pause"
)

type held struct{}

// Registers what the chat apps hold while icebath is paused, and hands the gateway the stop: a message that is no command and answers
// nothing is not passed on, and its chat is told so once for each stop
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
	return []pause.Hold{{Title: "Messages of chat apps", Waiting: -1,
		Resume: "A message that is no command and answers nothing is not passed on, and its chat is told so once. Commands such as " +
			"/unpause and answers to what the agent asked go through."}}
}
