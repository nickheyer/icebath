package bots

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// registerRunner registers the message relay with the runner host to process Bot Session runs and handle shutdown cleanup, and the
// limits on the slash commands other bots send, read from commands.
func registerRunner(registry *runner.Registry, messages *relay.Relay, commands *slash.Registry) {
	registry.Register(messages)
	registry.Register(relay.Commanding(commands))
}
