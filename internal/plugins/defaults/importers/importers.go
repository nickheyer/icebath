package importers

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/claudecode"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/codex"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/cursor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/grokbot"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/openbot"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/importers/openclaw"
)

func Register(registries *plugins.Registries) {
	openclaw.Register(registries)
	claudecode.Register(registries)
	codex.Register(registries)
	cursor.Register(registries)
	grokbot.Register(registries)
	openbot.Register(registries)
}
