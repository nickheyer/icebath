package delegationdefault

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerDelegation(registries.Delegation)
}
