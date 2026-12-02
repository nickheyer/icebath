package skills

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/bundled"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/optional"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills"
)

func Register(registries *plugins.Registries) {
	bundled.Register(registries)
	optional.Register(registries)
	// Before the skills' commands, so /design, /impeccable and Hallmark's install commands are names no skill's command takes
	design.Register(registries)
	skills.Register(registries)
	curator.Register(registries)
}
