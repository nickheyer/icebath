package skills

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, registries.Skills)
	hub := skills.Register(registries.Skills, registries.Terminal)
	tools.Register(registries.Tools, registries.Skills)
	prompt.Register(registries.Prompt, registries.Skills)
	taken := slash.Register(registries.Slash, registries.Skills)
	server.Register(registries.Server, registries.Config, registries.Skills, taken, hub, registries.Terminal)
	profile.Register(registries.Profile, registries.Config, registries.Skills)
	doctor.Register(registries.Doctor, registries.Skills, hub)
	migrate.Register(registries.Migrate, registries.Skills, hub)
	extensions.Register(registries.Extensions, registries.Skills, hub)
	cli.Register(registries.CLI)
	app.Register(registries.App, registries.Views)
}
