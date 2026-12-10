// Package camofox registers the Camofox browser plugin, tools, server endpoints, CLI commands, and backup exclusions.
package camofox

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/camofox/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	c := tools.Register(registries.Tools, registries.Sessions, registries.Browser, registries.Config)
	server.Register(registries.Server, registries.Config, c)
	cli.Register(registries.CLI)
	registerBackup(registries.Backup)
}
