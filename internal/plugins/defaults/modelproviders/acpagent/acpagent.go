package acpagent

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/acpagent/provider"
)

func Register(registries *plugins.Registries) {
	provider.Register(registries.Provider)
}
