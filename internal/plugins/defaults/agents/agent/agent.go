package agent

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/references"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/setup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/tools"
)

func Register(registries *plugins.Registries) {
	config.Register(registries.Config, registries.Provider.Options, prompt.Options, registries.Provider.Kept, registries.Gateway.Options)
	agent := server.Register(
		registries.Server,
		registries.Config,
		registries.Provider,
		registries.Transport,
		registries.Credentials,
		registries.Models,
		registries.Tools,
		registries.Sessions,
		registries.Slash,
		registries.Auxiliary,
		registries.Prompt,
		registries.Approvals,
		registries.Web,
		registries.Skills,
		registries.Contexts,
		registries.Terminal,
		registries.Worktrees,
		registries.Delegation,
		registries.Desktop,
		registries.Hooks,
		registries.Projects,
		registries.Trajectories,
	)
	agent.Hears(registries.Gateway)
	agent.Attended(registries.Windows)
	// A sudo password a session's command asks for is asked of the window that holds the session alone
	registries.Terminal.Host().Holding(agent.HeldBy)
	// No session of a profile is taken while an act moves or removes the profile's folder
	agent.Halting(registries.Profile.Halted)
	registerHooks(registries.Hooks)
	agent.Counts(registries.Tokenizers.Host())
	agent.Refers(registries.References.Host())
	references.Register(registries.References, registries.Tools, registries.Gateway, registries.Web, registries.Terminal.Host())
	hints := tools.Register(registries.Tools, registries.Sessions)
	prompt.Register(registries.Prompt, agent, registries.Skills, registries.Terminal.Host(), registries.Gateway)
	profile.Register(registries.Profile, registries.Config, agent)
	registerProvider(registries.Provider)
	slash.Register(registries.Slash, agent)
	status.Register(registries.Status, agent, registries.Provider, hints)
	setup.Register(registries.Setup, agent, registries.Provider, registries.Credentials, registries.Models)
	doctor.Register(registries.Doctor, agent, registries.Provider, registries.Terminal.Host(), registries.Models)
	monitoring.Register(registries.Monitoring, registries.Config, agent, hints)
	registerPause(registries.Pause, agent)
	registerBackup(registries.Backup)
	registerUninstall(registries.Uninstall)
	migrate.Register(registries.Migrate, registries.Provider, migrate.Listed(registries.Provider, registries.Credentials, registries.Models))
	registerRunner(registries.Runner, agent)
	registerGateway(registries.Gateway, agent)
	registerApi(registries.API, agent)
	registerAcp(registries.ACP, agent)
	extensions.Register(registries.Extensions, agent)
	asked := launch.Register(registries.Launch)
	app.Register(registries.App, registries.Views, asked, registries.Speech.Host())
	cli.Register(registries.CLI, registries.Launch, registries.SignIns, asked)
}
