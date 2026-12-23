package importers

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/claudecode"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/codex"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/cursor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/grokbot"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/openbot"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/importers/openclaw"
)

func Register(registries *plugins.Registries) {
	openclaw.Register(registries)
	claudecode.Register(registries)
	codex.Register(registries)
	cursor.Register(registries)
	grokbot.Register(registries)
	openbot.Register(registries)
}
