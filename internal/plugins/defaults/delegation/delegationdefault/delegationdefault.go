package delegationdefault

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/delegation/delegationdefault/delegation"
)

func Register(registries *plugins.Registries) {
	delegation.Register(registries.Delegation)
}
