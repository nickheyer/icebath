package mcp

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/acp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/hooks"
	catalog "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/mcp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/security"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	auxiliary.Register(registries.Auxiliary)
	catalog.Register(registries.MCP)
	helpers := tools.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport, Credentials: registries.Credentials,
		Packages: registries.Packages.Host(), Hooks: registries.Hooks.Host(), Terminal: registries.Terminal.Host(), Runner: registries.Runner.Host()}
	manager := tools.Register(registries.Tools, registries.Profile, registries.Config, registries.MCP, helpers, registries.Terminal.Host().Supervisor)
	runner.Register(registries.Runner, manager)
	hooks.Register(registries.Hooks)
	server.Register(registries.Server, registries.Config, manager, registries.Sessions, registries.Tools, registries.Approvals.Host(),
		registries.Hooks.Host(), registries.Gateway)
	slash.Register(registries.Slash, registries.Config, manager, registries.Sessions)
	acp.Register(registries.ACP, manager)
	extensions.Register(registries.Extensions, manager, registries.Tools)
	doctor.Register(registries.Doctor, manager)
	status.Register(registries.Status, manager)
	security.Register(registries.Security, manager)
	monitoring.Register(registries.Monitoring, registries.Config, manager)
	migrate.Register(registries.Migrate, manager)
	app.Register(registries.App, registries.Views)
	cli.Register(registries.CLI)
	backup.Register(registries.Backup)
}
