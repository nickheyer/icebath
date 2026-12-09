package turns

import (
	"context"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/running"
)

// The home of this icebath as the rooms keep it: its process key, which tells whether it still runs. Empty in a runtime nobody keyed and
// in a process with no record, where nothing is recorded and no home is known
func (r *Runtime) home() string {
	r.mu.Lock()
	key := r.key
	r.mu.Unlock()
	if key == nil {
		return ""
	}
	return key()
}

// Records this icebath as a home of the member in the room, a process the member's replies may run in. The homes are read first, so the
// common case, a home recorded before, stays off the rooms writer. A home that could not be recorded is logged and the reply goes on
func (r *Runtime) served(ctx context.Context, id, member string) {
	home := r.home()
	if home == "" {
		return
	}
	if homes, err := r.store.Homes(ctx, id, member); err == nil && slices.Contains(homes, home) {
		return
	}
	if err := r.store.RecordHome(ctx, id, member, home); err != nil {
		r.troubled(ctx, err, "This icebath could not be recorded as a home of a room member, so a lost reply of the member waits its full "+
			"time for a record of its run")
	}
}

// Records, right before the try runs here, that this icebath admitted it: a home of the member, and the home of the try, where the first
// home recorded for a try is kept. A member of another icebath runs its tries there, so nothing is recorded for it. A home that could not
// be recorded is logged and the reply goes on, as the homes sharpen how a lost reply is looked for and never decide whether a reply runs
func (r *Runtime) admitting(ctx context.Context, a *attempt) {
	home := r.home()
	if home == "" || a.member.Remote() {
		return
	}
	r.served(ctx, a.found.ID, a.member.ID)
	if err := r.store.RecordAttemptHome(ctx, a.found.ID, a.member.ID, a.task.Task, a.try.Generation, home); err != nil {
		r.troubled(ctx, err, "This icebath could not be recorded as the home of a room reply's try, so a lost try waits its full time for a "+
			"record of its run")
	}
}

// Whether a home that may still run the try of the task is known, and whether one of them is alive. The homes that may are the one that
// admitted the try, those that admitted a try of the member whose stop is not over while the task is stopping or put off, and every home
// the member was served from. Another icebath is alive while its process runs, and this one while a worker here follows the try, as it may
// be about to start the run. A runtime with no home knows none. A read that fails proves nothing, so a home may then be alive
func (r *Runtime) reachable(ctx context.Context, id, member string, task room.Task) (known, alive bool) {
	home := r.home()
	if home == "" {
		return false, false
	}
	var homes []string
	admitted, ok, err := r.store.AttemptHome(ctx, id, member, task.Task, task.Generation)
	if ok {
		homes = append(homes, admitted)
	}
	if err == nil && (task.Status == room.Stopping || task.Status == room.Deferred) {
		var stopping []string
		stopping, err = r.store.StoppingHomes(ctx, id, member)
		homes = append(homes, stopping...)
	}
	if err == nil {
		var recorded []string
		recorded, err = r.store.Homes(ctx, id, member)
		homes = append(homes, recorded...)
	}
	if err != nil {
		r.troubled(ctx, err, "The homes of a room member could not be read, so its reply waits its full time for a record of its run")
		return false, true
	}
	slices.Sort(homes)
	homes = slices.Compact(homes)
	origin := room.Origin(task.Identity, task.Generation)
	for _, each := range homes {
		if each == home && r.followed(origin) || each != home && running.Live(r.config.Dir(), each) {
			return true, true
		}
	}
	return len(homes) > 0, false
}

// Whether the member's home still matches the folder its replies run from: the profile is there, and this icebath holds none of the
// profile's replies back as its folder moves or goes
func (r *Runtime) current(profile string) bool {
	if !r.config.Exists(profile) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	held, ok := r.held[profile]
	return !ok || !held.After(time.Now())
}
