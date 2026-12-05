package agent

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/acp"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/cli"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/gateway"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/migrate"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/provider"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/references"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/setup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/uninstall"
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
	hooks.Register(registries.Hooks)
	agent.Counts(registries.Tokenizers.Host())
	agent.Refers(registries.References.Host())
	references.Register(registries.References, registries.Tools, registries.Gateway, registries.Web, registries.Terminal.Host())
	hints := tools.Register(registries.Tools, registries.Sessions)
	prompt.Register(registries.Prompt, agent, registries.Skills, registries.Terminal.Host(), registries.Gateway)
	profile.Register(registries.Profile, registries.Config, agent)
	provider.Register(registries.Provider)
	slash.Register(registries.Slash, agent)
	status.Register(registries.Status, agent, registries.Provider, hints)
	setup.Register(registries.Setup, agent, registries.Provider, registries.Credentials, registries.Models)
	doctor.Register(registries.Doctor, agent, registries.Provider, registries.Terminal.Host(), registries.Models)
	monitoring.Register(registries.Monitoring, registries.Config, agent, hints)
	pause.Register(registries.Pause, agent)
	backup.Register(registries.Backup)
	uninstall.Register(registries.Uninstall)
	migrate.Register(registries.Migrate, registries.Provider, migrate.Listed(registries.Provider, registries.Credentials, registries.Models))
	runner.Register(registries.Runner, agent)
	gateway.Register(registries.Gateway, agent)
	api.Register(registries.API, agent)
	acp.Register(registries.ACP, agent)
	extensions.Register(registries.Extensions, agent)
	asked := launch.Register(registries.Launch)
	app.Register(registries.App, registries.Views, asked, registries.Speech.Host())
	cli.Register(registries.CLI, registries.Launch, registries.SignIns, asked)
}
