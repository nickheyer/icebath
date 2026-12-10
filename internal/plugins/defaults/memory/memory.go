package memory

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb"
)

// Register registers the built-in notes plugin followed by external memory backends in Memory screen order.
func Register(registries *plugins.Registries) {
	notes.Register(registries)
	retaindb.Register(registries)
	byterover.Register(registries)
}
