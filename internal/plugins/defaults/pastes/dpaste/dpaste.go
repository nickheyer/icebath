package dpaste

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/pastes/dpaste/debug"
)

// dpaste.com: pastes kept the whole days asked and never deleted sooner, where a debug report goes when paste.rs does not take it
func Register(registries *plugins.Registries) {
	debug.Register(registries.Debug)
}
