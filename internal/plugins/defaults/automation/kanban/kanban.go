package kanban

import (
	"github.com/nickheyer/icebath/v2/internal/plugins"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/api"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/app"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/backup"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/hooks"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/notify"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/pause"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/profile"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/projects"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/prompt"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/runner"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/server"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/slash"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/status"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/tools"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/triage"
)

// The shared task board: boards of tasks every profile shares, the dispatcher that starts each ready task as a session of the profile it
// names through the runner host, the kanban tools workers and planners call, the chats that follow tasks, /kanban, the Kanban screen, the
// board as programs reach it over the HTTP API, and its boards as projects bind them
func Register(registries *plugins.Registries) {
	config.Register(registries.Config)
	auxiliary.Register(registries.Auxiliary)
	host := registries.Runner.Host()
	boards := board.New(registries.Config, registries.Hooks.Host(), host, registries.Worktrees.Host(), registries.Projects.Host())
	plans := triage.New(registries.Config, boards, host, registries.Provider)
	dispatcher := dispatch.New(registries.Config, boards, host, plans, registries.Skills)
	notifier := notify.New(registries.Config, boards, host, registries.Gateway.Host())
	runner.Register(registries.Runner, dispatcher, notifier)
	hooks.Register(registries.Hooks)
	tools.Register(registries.Tools, boards, host, dispatcher, plans)
	prompt.Register(registries.Prompt)
	verbs := server.Register(registries.Server, registries.Config, boards, host, dispatcher, plans)
	slash.Register(registries.Slash, verbs)
	api.Register(registries.API, verbs)
	profile.Register(registries.Profile, boards, dispatcher)
	projects.Register(registries.Projects, boards)
	app.Register(registries.App)
	status.Register(registries.Status, boards, dispatcher)
	doctor.Register(registries.Doctor, boards)
	monitoring.Register(registries.Monitoring, boards, dispatcher)
	backup.Register(registries.Backup)
	pause.Register(registries.Pause)
}
