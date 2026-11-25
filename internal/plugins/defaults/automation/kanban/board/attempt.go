package board

import (
	"context"
	"strconv"
)

// Source of every run of the board, the worker sessions' and the helper sessions', which the sessions record and the tools see
const Source = "kanban"

// The attempt a worker session works on: the board, the task and the run it may change, and how it was started. Every turn of the worker
// carries it on its context
type Attempt struct {
	Board, Task string
	Run         int64
	// Claim the run holds, which names the icebath that runs it
	Claim string
	// Profile the worker runs as
	Profile string
	// Folder it works in, and the branch of a worktree
	Workspace, Branch string
	// Title of the project the task is of, empty for none, and the kind of its workspace
	Project, Kind string
	Tenant        string
	// Claimed from review, so it reviews the work rather than doing it
	Review bool
	// Worked in a goal loop, with the most turns it takes
	Goal  bool
	Turns int
}

type attemptKey struct{}

// Context carrying the attempt
func Within(ctx context.Context, attempt Attempt) context.Context {
	return context.WithValue(ctx, attemptKey{}, attempt)
}

// Attempt the context carries, false outside a worker's turn
func AttemptOf(ctx context.Context) (Attempt, bool) {
	attempt, ok := ctx.Value(attemptKey{}).(Attempt)
	return attempt, ok
}

// Origin of the runs of an attempt, board/task/run, which stops them from any icebath
func Origin(board, task string, run int64) string {
	return board + "/" + task + "/" + strconv.FormatInt(run, 10)
}

// Asks the runner host to stop the turn of the attempt that runs the task under the run, in this icebath or another
func (s *Store) stop(task Task, run int64, why string) {
	if host := s.boards.Host(); host != nil && run != 0 {
		host.CancelOf(task.Assignee, Source, Origin(s.Slug(), task.ID, run), why)
	}
}
