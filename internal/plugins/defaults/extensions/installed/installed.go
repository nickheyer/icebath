// Package installed bridges extension-provided tools, commands, hooks, services, and UI components into icebath's registries.
package installed

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/approvals"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/browsers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/contexts"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/conversation"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/delegation"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/generate"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/idle"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/locales"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/logins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/memory"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/middleware"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/platforms"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/providers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/redaction"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/references"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/scheduler"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/secrets"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/service"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/signins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/skills"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/slash"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/terminals"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/tools"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/extensions/installed/web"
)

func Register(registries *plugins.Registries) {
	tools.Register(registries.Tools, registries.Extensions)
	slash.Register(registries.Slash, registries.Extensions, registries.Skills)
	hooks.Register(registries.Hooks, registries.Extensions)
	prompt.Register(registries.Prompt, registries.Extensions)
	references.Register(registries.References, registries.Extensions)
	skills.Register(registries.Skills, registries.Extensions)
	mcp.Register(registries.MCP, registries.Extensions)
	web.Register(registries.Web, registries.Extensions)
	secrets.Register(registries.Secrets, registries.Config, registries.Extensions)
	generate.Register(registries.Generation, registries.Config, registries.Extensions, registries.Monitoring, registries.Doctor)
	service.Register(registries.Speech, registries.Config, registries.Extensions, registries.Doctor, registries.Monitoring)
	registerJobs(registries.Runner, registries.Extensions)
	platforms.Register(registries.Gateway, registries.Config, registries.Extensions)
	conversation.Register(registries.Extensions, registries.Gateway)
	memory.Register(registries.Memory, registries.Extensions, registries.Monitoring)
	contexts.Register(registries.Contexts, registries.Slash, registries.Extensions, registries.Doctor, registries.Monitoring)
	providers.Register(registries.Provider, registries.Transport, registries.Models, registries.Credentials, registries.Tokenizers,
		registries.Extensions, registries.Doctor, registries.Monitoring)
	signins.Register(registries.Config, registries.Credentials, registries.Provider, registries.Backup,
		registries.Extensions, registries.Monitoring)
	logins.Register(registries.Vault, registries.Config, registries.Extensions)
	terminals.Register(registries.Terminal, registries.Extensions, registries.Skills, registries.Monitoring, registries.Uninstall,
		registries.Security)
	browsers.Register(registries.Browser, registries.Extensions, registries.Monitoring, registries.Uninstall)
	delegation.Register(registries.Delegation, registries.Transport, registries.Extensions, registries.Monitoring)
	approvals.Register(registries.Approvals, registries.Extensions)
	auxiliary.Register(registries.Auxiliary, registries.Extensions, registries.Provider, registries.Transport, registries.Credentials,
		registries.Sessions, registries.Models, registries.Doctor)
	scheduler.Register(registries.Runner, registries.Extensions, registries.Monitoring)
	idle.Register(registries.Runner, registries.Extensions, registries.Sessions, registries.Config)
	middleware.Register(registries.Transport, registries.Tools, registries.Extensions, registries.Doctor, registries.Status,
		registries.Monitoring)
	locales.Register(registries.Languages, registries.Extensions, registries.Doctor, registries.Security)
	redaction.Register(registries.Redaction, registries.Config, registries.Extensions)
}
