package openainative

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
)

func Register(registries *plugins.Registries) {
	registerWeb(registries.Web, registries.Provider, registries.Credentials)
}
