package kanban

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/notify"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
)

// The shared task board: boards of tasks every profile shares, the dispatcher that starts each ready task as a session of the profile it
// names through the runner host, the kanban tools workers and planners call, the chats that follow tasks, /kanban, the Kanban screen, the
// board as programs reach it over the HTTP API, and its boards as projects bind them
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	registerAuxiliary(registries.Auxiliary)
	host := registries.Runner.Host()
	boards := board.New(registries.Config, registries.Hooks.Host(), host, registries.Worktrees.Host(), registries.Projects.Host())
	plans := triage.New(registries.Config, boards, host, registries.Provider)
	dispatcher := dispatch.New(registries.Config, boards, host, plans, registries.Skills)
	notifier := notify.New(registries.Config, boards, host, registries.Gateway.Host())
	registerRunner(registries.Runner, dispatcher, notifier)
	registerHooks(registries.Hooks)
	tools.Register(registries.Tools, boards, host, dispatcher, plans)
	prompt.Register(registries.Prompt)
	verbs := server.Register(registries.Server, registries.Config, boards, host, dispatcher, plans)
	registerSlash(registries.Slash, verbs)
	api.Register(registries.API, verbs)
	profile.Register(registries.Profile, boards, dispatcher)
	registerProjects(registries.Projects, boards)
	app.Register(registries.App)
	status.Register(registries.Status, boards, dispatcher)
	doctor.Register(registries.Doctor, boards)
	monitoring.Register(registries.Monitoring, boards, dispatcher)
	registerBackup(registries.Backup)
	registerPause(registries.Pause)
}
