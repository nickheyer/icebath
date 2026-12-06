package raft

import (
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/raft/gateway"
)

// What the agent does in the sessions of Raft is watched, for the connection of its profile to hand Raft when it asks
func registerHooks(registry *hooks.Registry, activity *gateway.Activity) {
	registry.Register(activity)
}
