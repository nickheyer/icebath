package board

import "github.com/nickheyer/icebath/v2/internal/hooks"

// Fires describes the kanban hook points displayed in the hooks UI and doctor checks.
var Fires = []hooks.Site{
	{Point: hooks.KanbanTaskClaimed, By: "the task board", When: "when a worker claims a task"},
	{Point: hooks.KanbanTaskCompleted, By: "the task board", When: "when a task is completed"},
	{Point: hooks.KanbanTaskBlocked, By: "the task board", When: "when a task is blocked"},
	{Point: hooks.KanbanTaskUpdated, By: "the task board",
		When: "when a task is reassigned, has its model or workspace changed, or is edited"},
	{Point: hooks.KanbanWorkerSpawned, By: "the task board", When: "when a worker starts on a task"},
	{Point: hooks.KanbanWorkerExited, By: "the task board", When: "when a worker exits without returning its task"},
}
