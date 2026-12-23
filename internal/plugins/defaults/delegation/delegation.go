package delegation

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/delegation/delegationdefault"
)

func Register(registries *plugins.Registries) {
	delegationdefault.Register(registries)
}
