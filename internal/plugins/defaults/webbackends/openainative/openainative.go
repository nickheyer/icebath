package openainative

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerWeb(registries.Web, registries.Provider, registries.Credentials)
}
