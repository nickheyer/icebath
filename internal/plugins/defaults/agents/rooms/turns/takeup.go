package turns

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TakeUp decides whether an interrupted runner execution from a prior process should resume in its existing session or fail.
// Resumes only if the room still awaits that attempt, the member is local and authorized, and the session is bound to that seat.
func (r *Runtime) TakeUp(ctx context.Context, _ *config.Config, cut runner.Cut) runner.Taking {
	fail := runner.Taking{Way: runner.TakeFail}
	if cut.Stopping || cut.Record.Session == "" || cut.Record.Attempt >= cutTries {
		return fail
	}
	found, task, ok := r.awaited(ctx, cut.Record.Origin)
	if !ok {
		return fail
	}
	member, seated := found.Member(task.Work.Member)
	if !seated || member.Remote() {
		return fail
	}
	r.served(ctx, found.ID, member.ID)
	if !r.bound(ctx, found, member, cut.Record.Session) {
		return fail
	}
	// Check member authorization only; the task's active state was verified in awaited.
	guard, allowed, err := r.allowed(ctx, found, member, nil, 0, guardResume)
	if err != nil || !allowed {
		return fail
	}
	// Stage the reply's files again from the room, so the paths its session already names hold the bytes the room keeps for them. A
	// reply whose files cannot be staged is cut, and the room queues it to start over or puts it off.
	if _, _, err := files.Hand(ctx, r.store, r.shells, r.host.Settings(member.Profile), task); err != nil {
		log.Warn().Str("room", found.ID).Str("member", member.ID).Str("task", task.Task).Err(err).
			Msg("Failed to stage room reply files for an interrupted reply")
		return runner.Taking{Way: runner.TakeFail, Why: "The room reply files could not be staged again after icebath restarted: " +
			strs.Full(err.Error())}
	}
	request := cut.Resumed()
	request.Principal = authority.Principal(guard.Owner)
	request.RequestID = resumedRequest(task.Identity, task.Generation, max(cut.Record.Attempt, 1)+1)
	request.Hosted = r.store.Guarded(guard, found.Epoch)
	return runner.Taking{Way: runner.TakeResume, Request: request}
}

// resumedRequest appends the attempt number to the base hosted request ID so each resume attempt has a distinct ledger input ID.
func resumedRequest(i room.Identity, generation int64, attempt int) string {
	return hostedRequest(i, generation) + ":" + strconv.Itoa(attempt)
}

// awaited returns the room and running/indeterminate task matching origin if the room still expects that generation.
func (r *Runtime) awaited(ctx context.Context, origin string) (room.Room, room.Task, bool) {
	parts := strings.Split(origin, "/")
	if len(parts) != 3 {
		return room.Room{}, room.Task{}, false
	}
	generation, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return room.Room{}, room.Task{}, false
	}
	found, err := r.store.Room(ctx, parts[0], false)
	if err != nil {
		return room.Room{}, room.Task{}, false
	}
	tasks, err := r.store.Tasks(ctx, parts[0], room.Running, room.Indeterminate)
	if err != nil {
		return room.Room{}, room.Task{}, false
	}
	at := slices.IndexFunc(tasks, func(task room.Task) bool { return task.Task == parts[1] && task.Generation == generation })
	if at < 0 {
		return room.Room{}, room.Task{}, false
	}
	return found, tasks[at], true
}
