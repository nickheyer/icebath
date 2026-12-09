package design

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/skills"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/status"
)

// Registers the design skill packs alpha compiled into icebath. Google's Elephant-Goldfish Model has specs drafted here and reviewed by
// reviewers in fresh subagents. Nutlope's Hallmark lints the agent's writing and brings its install commands. Paul Bakaus's Impeccable is
// rendered for icebath, with /impeccable and a check for each write on the engine found or downloaded here. The pack files are shipped the
// way alpha packed them and served from the settings folder. /design shows the packs and switches between them
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	p := packs.New(registries.Terminal.Host(), registries.Packages.Host(), registries.Skills)
	skills.Register(registries.Skills, p)
	hooks.Register(registries.Hooks, p, registries.Tools)
	verbs := server.Register(registries.Server, registries.Config, p)
	slash.Register(registries.Slash, verbs, p)
	doctor.Register(registries.Doctor, p)
	status.Register(registries.Status, p)
	registerSecurity(registries.Security, p)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
	registerMonitoring(registries.Monitoring, p)
}
