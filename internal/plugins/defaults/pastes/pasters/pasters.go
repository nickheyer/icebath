package pasters

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/pastes/pasters/debug"
)

// Register registers the paste.rs debug paste service.
func Register(registries *plugins.Registries) {
	debug.Register(registries.Debug)
}
