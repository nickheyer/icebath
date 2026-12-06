package bots

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The relay has the messages into Bot Sessions answered as runs of the source of the bots while the server runs, takes up those an icebath
// that went away left, delivers results to Bot Sessions, and lets go of the messages of a profile before its folder moves or goes and of
// every one as icebath stops
func registerRunner(registry *runner.Registry, messages *relay.Relay) {
	registry.Register(messages)
}
