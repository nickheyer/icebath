package toolsets

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/toolsets/setup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/toolsets/tools"
)

// The toolsets icebath ships: the composites made of other toolsets, and what the sessions of each place get until a person changes it;
// and what the blank slate of the first run keeps of them
func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools)
	setup.Register(registries.Setup, registries.Tools)
}
