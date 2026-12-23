package kanban

import (
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/notify"
	"github.com/lotekrelay/icebath/v2/internal/runner"
)

// registerRunner registers the task dispatcher and notification listener with the runner.
func registerRunner(registry *runner.Registry, dispatcher *dispatch.Dispatcher, notifier *notify.Notifier) {
	registry.Register(dispatcher)
	registry.Register(notifier)
}
