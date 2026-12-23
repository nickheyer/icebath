package turns

import (
	"context"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/running"
)

// home returns this instance's process key, or "" if unkeyed or unrecorded.
func (r *Runtime) home() string {
	r.mu.Lock()
	key := r.key
	r.mu.Unlock()
	if key == nil {
		return ""
	}
	return key()
}

// served records this process as a known host for the member, reading first to avoid unnecessary writes.
func (r *Runtime) served(ctx context.Context, id, member string) {
	home := r.home()
	if home == "" {
		return
	}
	if homes, err := r.store.Homes(ctx, id, member); err == nil && slices.Contains(homes, home) {
		return
	}
	if err := r.store.RecordHome(ctx, id, member, home); err != nil {
		r.troubled(ctx, err, "Failed to record process as room member host")
	}
}

// admitting records this process as a member host and as the first-seen host for this reply attempt before dispatching.
func (r *Runtime) admitting(ctx context.Context, a *attempt) {
	home := r.home()
	if home == "" || a.member.Remote() {
		return
	}
	r.served(ctx, a.found.ID, a.member.ID)
	if err := r.store.RecordAttemptHome(ctx, a.found.ID, a.member.ID, a.task.Task, a.try.Generation, home); err != nil {
		r.troubled(ctx, err, "Failed to record process as attempt host")
	}
}

// reachable reports whether any candidate host for task is known and whether any of those hosts is currently alive.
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
		r.troubled(ctx, err, "Failed to read member host records")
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

// current reports whether profile exists and is not temporarily held during a directory move or removal.
func (r *Runtime) current(profile string) bool {
	if !r.config.Exists(profile) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	held, ok := r.held[profile]
	return !ok || !held.After(time.Now())
}
