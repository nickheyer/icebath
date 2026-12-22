package memory

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb"
)

// Register registers the built-in notes plugin followed by the external memory services, in the order /memory services lists them.
func Register(registries *plugins.Registries) {
	notes.Register(registries)
	retaindb.Register(registries)
	byterover.Register(registries)
}
