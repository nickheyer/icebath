package mcp

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/acp"
	mcpapi "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/extensions"
	catalog "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/migrate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/monitoring"
	mcpprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/security"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	catalog.Register(registries.MCP)
	helpers := tools.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport, Credentials: registries.Credentials,
		Packages: registries.Packages.Host(), Hooks: registries.Hooks.Host(), Terminal: registries.Terminal.Host(), Runner: registries.Runner.Host(),
		Approvals: registries.Approvals.Host()}
	manager := tools.Register(registries.Tools, registries.Profile, registries.Config, registries.MCP, helpers, registries.Terminal.Host().Supervisor)
	registerRunner(registries.Runner, manager)
	registerHooks(registries.Hooks)
	verbs := server.Register(registries.Server, registries.Config, manager, registries.Sessions, registries.Tools, registries.Approvals.Host(),
		registries.Hooks.Host(), registries.Gateway, registries.MCP.Host())
	mcpapi.Register(registries.API)
	slash.Register(registries.Slash, registries.Config, manager, registries.Sessions, verbs)
	status.Register(registries.Status, manager)
	acp.Register(registries.ACP, manager)
	mcpprompt.Register(registries.Prompt, manager)
	extensions.Register(registries.Extensions, manager, registries.Tools)
	doctor.Register(registries.Doctor, manager)
	security.Register(registries.Security, manager)
	monitoring.Register(registries.Monitoring, registries.Config, manager)
	migrate.Register(registries.Migrate, manager)
	registerBackup(registries.Backup)
}
