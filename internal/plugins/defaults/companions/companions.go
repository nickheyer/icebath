package companions

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets"
)

func Register(registries *plugins.Registries) {
	pet.Register(registries)
	widgets.Register(registries)
}
