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

// Register registers the design skill packs (Google's Elephant-Goldfish Model, Nutlope's Hallmark, and Paul Bakaus's Impeccable),
// along with their slash commands, hooks, health checks, and services.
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
