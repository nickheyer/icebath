package turns

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// What becomes of the run of a member's reply an icebath left cut off. As icebath stops it ends as stopped now, and the reply waits its
// turn again as every reply running here does. Found cut off by an icebath that ended, it goes on in its session from where it was, so
// what the member did is not done twice, while the room still waits for that try of the reply, the run had its session, it was not cut
// off time after time, the member is a local member the room still seats, the session serves that member's seat, and the member check
// of the room lets the member take the run up. This icebath is recorded as a home of the member first. The run goes on with a message
// admitted for the room's owner, under a request id of its own for the try and the attempt, behind the member check of the member. The
// room settles the reply from it as it ends. Any other is told as cut off, and the room puts the reply back in the queue, or off once it
// was cut off time after time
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
	// The member alone is checked: the task's standing is the one awaited judged, as no check names a try that was lost
	guard, allowed, err := r.allowed(ctx, found, member, nil, 0, guardResume)
	if err != nil || !allowed {
		return fail
	}
	request := cut.Resumed()
	request.Principal = authority.Principal(guard.Owner)
	request.RequestID = resumedRequest(task.Identity, task.Generation, max(cut.Record.Attempt, 1)+1)
	request.Hosted = r.store.Guarded(guard, found.Epoch)
	return runner.Taking{Way: runner.TakeResume, Request: request}
}

// The request id of the message a cut run of the try of the generation goes on with as the attempt: the request id of the try, a colon
// and the attempt. It differs from the one the try's own message was admitted under, so the ledger takes it as an input of its own, and
// it is the same in every icebath that takes the run up as that attempt
func resumedRequest(i room.Identity, generation int64, attempt int) string {
	return hostedRequest(i, generation) + ":" + strconv.Itoa(attempt)
}

// The room and the task of the try of the reply the origin names, and whether the room still waits for that try: its task runs, or was
// lost, at that very try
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
