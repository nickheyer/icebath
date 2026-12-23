package kanban

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/api"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/notify"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/profile"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/prompt"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/server"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/status"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/tools"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
)

// Register initializes and wires the shared kanban board, dispatcher, tools, slash commands, HTTP API, and integrations.
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	host := registries.Runner.Host()
	boards := board.New(registries.Config, registries.Hooks.Host(), host, registries.Worktrees.Host(), registries.Projects.Host())
	// A task pinned to a provider its assignee's profile renames or removes follows the change.
	registries.Provider.Register(board.Pins{Boards: boards})
	plans := triage.New(registries.Config, boards, host, registries.Provider)
	dispatcher := dispatch.New(registries.Config, boards, host, plans, registries.Skills, registries.Provider, registries.Models)
	notifier := notify.New(registries.Config, boards, host, registries.Gateway.Host())
	registerRunner(registries.Runner, dispatcher, notifier)
	registerHooks(registries.Hooks)
	tools.Register(registries.Tools, boards, host, dispatcher, plans)
	prompt.Register(registries.Prompt)
	// The board list stream hears project changes, which rename or archive the projects boards link to.
	helpers := server.Helpers{Tasks: registries.Auxiliary, Providers: registries.Provider, Transports: registries.Transport,
		Credentials: registries.Credentials, Changes: registries.Changes}
	if gw := registries.Gateway.Host(); gw != nil {
		helpers.Places = gw
	}
	verbs := server.Register(registries.Server, registries.Config, boards, host, dispatcher, plans, helpers)
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, verbs)
	profile.Register(registries.Profile, boards, dispatcher)
	registerProjects(registries.Projects, boards)
	status.Register(registries.Status, boards, dispatcher)
	doctor.Register(registries.Doctor, boards)
	monitoring.Register(registries.Monitoring, boards, dispatcher)
	registerBackup(registries.Backup)
	registerPause(registries.Pause)
}
