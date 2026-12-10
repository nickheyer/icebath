package agent

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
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
	// A sudo password that a session's command needs is asked only from the window with that session
	registries.Terminal.Host().Holding(agent.HeldBy)
	// A profile's sessions are not started while an action moves or removes the profile's folder
	agent.Halting(registries.Profile.Halted)
	// A worktree an active goal works in stays until the goal stops
	registries.Worktrees.Register(agent.GoalTrees())
	registerHooks(registries.Hooks)
	agent.Counts(registries.Tokenizers.Host())
	agent.Refers(registries.References.Host())
	// A request without a language is answered in the language the session's settings choose
	agent.Speaking(registries.Languages.Host().For)
	// The agent tells post-turn hooks the review cadence the memory plugin keeps
	agent.Remembers(registries.Memory)
	// The transcripts show the notes a model writes between steps apart from its reasoning as the agent's setting says
	registerSessions(registries.Sessions)
	references.Register(registries.References, registries.Tools, registries.Gateway, registries.Web, registries.Terminal.Host())
	hints := tools.Register(registries.Tools, registries.Sessions)
	prompt.Register(registries.Prompt, agent, registries.Skills, registries.Terminal.Host(), registries.Gateway, registries.Tools)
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
	migrate.Register(registries.Migrate, registries.Provider, migrate.Listed(registries.Provider, registries.Credentials, registries.Models),
		registries.Tools)
	registerRunner(registries.Runner, agent)
	registerGateway(registries.Gateway, agent)
	registerApi(registries.API, agent)
	registerAcp(registries.ACP, agent)
	extensions.Register(registries.Extensions, agent)
	asked := launch.Register(registries.Launch)
	// Keeps the launch's flags for the screens a terminal app registers later
	registries.Made.Keep(asked)
	cli.Register(registries.CLI, registries.Launch, asked)
}
