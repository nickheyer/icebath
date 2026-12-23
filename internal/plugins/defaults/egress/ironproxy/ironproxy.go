package ironproxy

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/egress/ironproxy/terminal"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	packages.Register(registries.Packages)
	egress := terminal.Register(registries.Terminal, registries.Profile, registries.Config, registries.Packages, registries.Secrets)
	verbs := server.Register(registries.Server, registries.Config, egress, registries.Secrets)
	slash.Register(registries.Slash, registries.Config, verbs, registries.Sessions)
	status.Register(registries.Status, egress)
	registerDoctor(registries.Doctor, egress)
	security.Register(registries.Security)
	registerBackup(registries.Backup)
}
