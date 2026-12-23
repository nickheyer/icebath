package dispatch

import "github.com/lotekrelay/icebath/v2/internal/hooks"

// Fires lists the hook sites emitted by the kanban dispatcher.
var Fires = []hooks.Site{
	{Point: hooks.KanbanWorkerStaleClaim, By: "the task board", When: "when a task with a stalled or missing worker is returned to the queue"},
	{Point: hooks.KanbanDispatchTick, By: "the task board", When: "after each dispatch pass"},
}
