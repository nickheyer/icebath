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
	// Tell clients that follow change signals when a feature says a list they show moved.
	agent.Signals(registries.Changes)
	// Prompt only the originating window when a session command requests a sudo password.
	registries.Terminal.Host().Holding(agent.HeldBy)
	// Prevent starting sessions while the profile directory is being moved or deleted.
	agent.Halting(registries.Profile.Halted)
	// Preserve git worktrees used by active goals until the goal completes.
	registries.Worktrees.Register(agent.GoalTrees())
	registerHooks(registries.Hooks)
	agent.Counts(registries.Tokenizers.Host())
	agent.Refers(registries.References.Host())
	// Fall back to the session's configured language when a request omits one.
	agent.Speaking(registries.Languages.Host().For)
	// Supply memory plugin review cadence to post-turn hooks.
	agent.Remembers(registries.Memory)
	// Control whether session transcripts display intermediate model commentary separately from reasoning.
	registerSessions(registries.Sessions)
	references.Register(registries.References, registries.Tools, registries.Gateway, registries.Web, registries.Terminal.Host())
	hints := tools.Register(registries.Tools, registries.Sessions)
	prompt.Register(registries.Prompt, agent, registries.Skills, registries.Terminal.Host(), registries.Gateway, registries.Tools)
	profile.Register(registries.Profile, registries.Config, agent)
	registerProvider(registries.Provider)
	// The gateway owns the tool progress of each chat app, which /verbose steps there. A registry outside a gateway has no chat apps.
	var chat slash.ChatVerbose
	if gw := registries.Gateway.Host(); gw != nil {
		chat = gw
	}
	slash.Register(registries.Slash, agent, chat)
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
	// Store launch flags for terminal app screens registered later.
	registries.Made.Keep(asked)
	cli.Register(registries.CLI, registries.Launch, asked)
}
