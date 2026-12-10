package bots

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/relay"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// registerRunner registers the message relay with the runner host to process Bot Session runs and handle shutdown cleanup.
func registerRunner(registry *runner.Registry, messages *relay.Relay) {
	registry.Register(messages)
}
