package delegationdefault

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerDelegation(registries.Delegation)
}
