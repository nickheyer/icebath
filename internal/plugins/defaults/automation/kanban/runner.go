package kanban

import (
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/notify"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The dispatcher passes over the boards while the server runs and starts the ready tasks of the profiles whose schedules this icebath runs,
// its attempts ending as a profile's folder moves or goes. The notifier tells the chats and sessions that follow tasks what became of them
func registerRunner(registry *runner.Registry, dispatcher *dispatch.Dispatcher, notifier *notify.Notifier) {
	registry.Register(dispatcher)
	registry.Register(notifier)
}
