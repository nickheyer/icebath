package pasters

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/pastes/pasters/debug"
)

// paste.rs: pastes kept until they are deleted, which the debug report deletes once their time is up
func Register(registries *plugins.Registries) {
	debug.Register(registries.Debug)
}
