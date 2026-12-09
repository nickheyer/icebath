// Package installed registers the things each profile's extensions bring into the same registries the compiled-in plugins fill: tools,
// slash commands, hooks, prompt sections, @ reference prefixes, skills, MCP servers, web backends, secret stores, picture and video
// services, speech, chat apps, the scheduled jobs their manifests offer, memory services, the engines that keep long sessions within the
// model's limit, kinds of model provider, ways to sign in to providers, password managers for the autofill vault, places where the agent's
// commands run, browsers, ways to run the agent's subagents, ways to ask for approvals, helper tasks that run on the profile's models,
// schedulers that decide when jobs run, middlewares around model requests and tool calls, language packs and patterns for masking. Each
// role takes its own kinds of registration
package installed

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/approvals"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/browsers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/contexts"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/delegation"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/generate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/locales"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/logins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/mcp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/memory"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/middleware"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/platforms"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/providers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/redaction"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/references"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/scheduler"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/secrets"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/service"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/signins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/skills"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/terminals"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/extensions/installed/web"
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
	memory.Register(registries.Memory, registries.Extensions, registries.Monitoring)
	contexts.Register(registries.Contexts, registries.Slash, registries.Extensions, registries.Doctor, registries.Monitoring)
	providers.Register(registries.Provider, registries.Transport, registries.Models, registries.Credentials, registries.Tokenizers,
		registries.Extensions, registries.Doctor, registries.Monitoring)
	signins.Register(registries.Server, registries.Config, registries.Credentials, registries.Provider, registries.Backup,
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
	middleware.Register(registries.Transport, registries.Tools, registries.Extensions, registries.Doctor, registries.Status,
		registries.Monitoring)
	locales.Register(registries.Languages, registries.Extensions, registries.Doctor, registries.Security)
	redaction.Register(registries.Redaction, registries.Config, registries.Extensions)
}
