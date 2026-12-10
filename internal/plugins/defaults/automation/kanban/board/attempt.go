package board

import (
	"context"
	"strconv"
)

// Source identifies kanban-originated worker and helper sessions.
const Source = "kanban"

// Attempt identifies the active board task run attached to a worker session context.
type Attempt struct {
	Board, Task string
	Run         int64
	// Lock claim identifier owned by the running instance.
	Claim string
	// Execution profile name for the worker.
	Profile string
	// Working directory path and optional git branch.
	Workspace, Branch string
	// Linked project title (if any) and workspace kind.
	Project, Kind string
	Tenant        string
	// True when claimed from review rather than ready.
	Review bool
	// True when running in a goal loop, with optional max turn count.
	Goal  bool
	Turns int
}

type attemptKey struct{}

// Within attaches attempt to ctx.
func Within(ctx context.Context, attempt Attempt) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt)
}

// AttemptOf extracts the active Attempt from ctx, if present.
func AttemptOf(ctx context.Context) (Attempt, bool) {
	attempt, ok := ctx.Value(attemptKey{}).(Attempt)
	return attempt, ok
}

// Origin returns the canonical board/task/run identifier for an attempt.
func Origin(board, task string, run int64) string {
	return board + "/" + task + "/" + strconv.FormatInt(run, 10)
}

// stop cancels any active turn for task run via the runner host.
func (s *Store) stop(task Task, run int64, why string) {
	if host := s.boards.Host(); host != nil && run != 0 {
		host.CancelOf(task.Assignee, Source, Origin(s.Slug(), task.ID, run), why)
	}
}
