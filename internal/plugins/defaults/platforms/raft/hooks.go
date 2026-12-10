package raft

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/gateway"
)

// registerHooks registers the Raft activity hook listener.
func registerHooks(registry *hooks.Registry, activity *gateway.Activity) {
	registry.Register(activity)
}
