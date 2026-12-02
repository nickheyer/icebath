package design

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/skills"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/uninstall"
)

// The design skill packs alpha compiled in: Google's Elephant-Goldfish Model, whose specs are drafted here and reviewed by reviewers in
// fresh subagents; Nutlope's Hallmark, with its lint of what the agent writes and its install commands; and Paul Bakaus's Impeccable,
// rendered for icebath, with /impeccable and its checks of each write on the engine found or downloaded here. Their files are carried as
// alpha packed them and served from the settings folder; /design and its screen to see and switch them
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	p := packs.New(registries.Terminal.Host(), registries.Packages.Host(), registries.Skills)
	skills.Register(registries.Skills, p)
	hooks.Register(registries.Hooks, p, registries.Tools)
	verbs := server.Register(registries.Server, registries.Config, p)
	slash.Register(registries.Slash, verbs, p)
	app.Register(registries.App)
	doctor.Register(registries.Doctor, p)
	status.Register(registries.Status, p)
	security.Register(registries.Security, p)
	backup.Register(registries.Backup)
	uninstall.Register(registries.Uninstall)
	monitoring.Register(registries.Monitoring, p)
}
