package skills

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/extensions"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/profile"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, registries.Skills)
	hub := skills.Register(registries.Skills, registries.Terminal)
	tools.Register(registries.Tools, registries.Skills)
	prompt.Register(registries.Prompt, registries.Skills)
	verbs := server.NewVerbs(hub, registries.Terminal)
	taken := slash.Register(registries.Slash, registries.Skills, hub, registries.Prompt, verbs)
	server.Register(registries.Server, registries.Config, registries.Skills, taken, verbs, registries.Windows)
	profile.Register(registries.Profile, registries.Config, registries.Skills)
	doctor.Register(registries.Doctor, registries.Skills, hub)
	migrate.Register(registries.Migrate, registries.Skills, hub)
	extensions.Register(registries.Extensions, registries.Skills, hub)
}
