package dispatch

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the board's dispatcher the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.KanbanWorkerStaleClaim, By: "the task board", When: "as a task whose worker went away or stalled is put back"},
	{Point: hooks.KanbanDispatchTick, By: "the task board", When: "after each pass that hands out tasks"},
}
