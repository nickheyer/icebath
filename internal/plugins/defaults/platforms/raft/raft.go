package raft

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/gateway"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/raft/terminal"
)

// Register registers Raft config, gateway channel, activity hooks, and terminal env provider.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	activity := gateway.Register(registries.Gateway, registries.Terminal.Host())
	registerHooks(registries.Hooks, activity)
	terminal.Register(registries.Terminal)
}
