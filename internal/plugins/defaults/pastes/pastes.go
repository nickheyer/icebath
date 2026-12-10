package pastes

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/pastes/dpaste"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/pastes/pasters"
)

// Register registers debug paste services in fallback order.
func Register(registries *plugins.Registries) {
	pasters.Register(registries)
	dpaste.Register(registries)
}
