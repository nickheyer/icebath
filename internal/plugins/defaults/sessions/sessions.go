package sessions

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite"
)

func Register(registries *plugins.Registries) {
	sqlite.Register(registries)
}
