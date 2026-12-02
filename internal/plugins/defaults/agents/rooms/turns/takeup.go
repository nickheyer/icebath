package turns

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// What becomes of the run of a member's reply an icebath left cut off. As icebath stops it ends as stopped now, and the reply waits its
// turn again as every reply running here does. Found cut off by an icebath that ended, it goes on in its session from where it was, so
// what the member did is not done twice, while the room still waits for that try of the reply, the run had its session and it was not cut
// off time after time; the room settles the reply from it as it ends. Any other is told as cut off, and the room puts the reply back in
// the queue, or off once it was cut off time after time
func (r *Runtime) TakeUp(ctx context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	if cut.Stopping || cut.Record.Session == "" || cut.Record.Attempt >= cutTries || !r.awaited(ctx, cut.Record.Origin) {
		return runner.Taking{Way: runner.TakeFail}
	}
	return runner.Taking{Way: runner.TakeResume, Request: cut.Resumed()}
}

// Whether the room still waits for the try of the reply the origin names: its task runs, or was lost, at that very try
func (r *Runtime) awaited(ctx context.Context, origin string) bool {
	parts := strings.Split(origin, "/")
	if len(parts) != 3 {
		return false
	}
	generation, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return false
	}
	tasks, err := r.store.Tasks(ctx, parts[0], room.Running, room.Indeterminate)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(tasks, func(task room.Task) bool { return task.Task == parts[1] && task.Generation == generation })
}
