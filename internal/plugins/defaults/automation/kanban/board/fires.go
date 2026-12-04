package board

import "github.com/nickheyer/icebath/v2/internal/hooks"

// The moments of the task board the hook points hear of, which the hooks screen and Doctor say of each point
var Fires = []hooks.Site{
	{Point: hooks.KanbanTaskClaimed, By: "the task board", When: "when a worker claims a task"},
	{Point: hooks.KanbanTaskCompleted, By: "the task board", When: "as a task is marked done"},
	{Point: hooks.KanbanTaskBlocked, By: "the task board", When: "when a task is blocked"},
	{Point: hooks.KanbanTaskUpdated, By: "the task board",
		When: "as a task is given to another profile, held to another model, pointed at another workspace or edited"},
	{Point: hooks.KanbanWorkerSpawned, By: "the task board", When: "as a worker starts on a task"},
	{Point: hooks.KanbanWorkerExited, By: "the task board", When: "when a worker exits without returning its task"},
}
