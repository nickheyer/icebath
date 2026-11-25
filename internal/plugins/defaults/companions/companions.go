package companions

import (
	"github.com/nickheyer/icebath/internal/plugins"
	"github.com/nickheyer/icebath/internal/plugins/defaults/companions/pet"
	"github.com/nickheyer/icebath/internal/plugins/defaults/companions/widgets"
)

func Register(registries *plugins.Registries) {
	pet.Register(registries)
	widgets.Register(registries)
}
