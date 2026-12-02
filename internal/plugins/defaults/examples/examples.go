package examples

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/examples/apluginexample"
)

func Register(registries *plugins.Registries) {
	apluginexample.Register(registries)
}
