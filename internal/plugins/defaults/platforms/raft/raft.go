package raft

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/terminal"
)

// Raft: a workspace the agent takes part in through the raft program, woken by hints that something waits there, what the agent does
// in its sessions kept for Raft to ask for, and the profile the agent's commands run the raft program as
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	activity := gateway.Register(registries.Gateway, registries.Terminal.Host())
	hooks.Register(registries.Hooks, activity)
	terminal.Register(registries.Terminal)
}
