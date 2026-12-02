package memory

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/byterover"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/retaindb"
)

// Registers the built-in notes, then the outside memory services in the order the Memory screen lists them
func Register(registries *plugins.Registries) {
	notes.Register(registries)
	retaindb.Register(registries)
	byterover.Register(registries)
}
