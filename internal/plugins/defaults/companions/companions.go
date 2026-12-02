package companions

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets"
)

func Register(registries *plugins.Registries) {
	pet.Register(registries)
	widgets.Register(registries)
}
