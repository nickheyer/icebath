package toolsets

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/toolsets/setup"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/toolsets/tools"
)

// Register registers built-in toolsets, platform bundles, and first-run defaults.
func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools)
	setup.Register(registries.Setup, registries.Tools)
}
