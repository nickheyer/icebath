package turns

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// worker executes rounds of preparation, recovery, and reply dispatch for a single room under a leased lock.
type worker struct {
	runtime *Runtime
	binding room.Binding
	// Current room lease, renewed at half its TTL.
	lease room.Lease
	// Set when the lease expires, authority transfers, or the room is removed.
	lost bool
	// Set when work is waiting on an external dependency (such as a stopping remote run).
	blocked bool
	// Earliest time the room should be polled again (zero for immediate).
	until time.Time
	// Tracks whether work was performed and the wake counter at the start of the last round.
	did  bool
	seen int64
}

// gone reports whether err indicates the lease or room authority is no longer valid.
func gone(err error) bool {
	return errors.Is(err, room.ErrStaleLease) || errors.Is(err, room.ErrAuthority) || errors.Is(err, room.ErrNoRoom)
}

// moved reports whether err indicates the task or room state changed concurrently and the worker should stop acting on it.
func moved(err error) bool {
	return gone(err) || errors.Is(err, room.ErrStaleTask) || errors.Is(err, room.ErrTransition) || errors.Is(err, room.ErrNoTask) ||
		errors.Is(err, room.ErrTaskTaken) || errors.Is(err, room.ErrClosed)
}

// work acquires a room lease, recovers orphaned runs, and loops through rounds until idle, blocked, or stopped.
func (r *Runtime) work(binding room.Binding) {
	w := &worker{runtime: r, binding: binding, seen: r.woken(binding.Room)}
	// Back off until the next idle poll if blocked or idle with no explicit retry deadline.
	defer func() {
		if (w.blocked || !w.did) && w.until.IsZero() {
			w.until = time.Now().Add(r.idle)
		}
		r.leave(binding.Room, w.until, w.seen)
	}()
	ctx := context.Background()
	lease, err := r.store.Acquire(ctx, binding, r.process(), room.LeaseTTL)
	switch {
	case errors.Is(err, room.ErrLeaseHeld) || gone(err):
		return
	case err != nil:
		r.troubled(ctx, err, "Failed to acquire room lease")
		return
	}
	w.lease = lease
	if !w.recover(ctx) {
		return
	}
	for !r.stopping() && w.renew(ctx) {
		w.seen = r.woken(binding.Room)
		progress := w.round(ctx)
		if w.lost {
			return
		}
		if !progress {
			break
		}
		w.did = true
	}
	if w.lost {
		return
	}
	if err := r.store.Release(ctx, w.lease); err != nil && !moved(err) {
		r.troubled(ctx, err, "Failed to release room lease; it will expire automatically")
	}
}

// recover marks orphaned running tasks from prior leases as indeterminate once per lease generation.
func (w *worker) recover(ctx context.Context) bool {
	r := w.runtime
	r.mu.Lock()
	looked := r.recovered[w.lease.Room] == w.lease.Generation
	r.mu.Unlock()
	if looked {
		return true
	}
	_, lost, err := r.store.Recover(ctx, w.lease)
	switch {
	case gone(err):
		w.lost = true
		return false
	case err != nil:
		r.troubled(ctx, err, "Failed to recover orphaned tasks for room")
		if err := r.store.Release(ctx, w.lease); err != nil && !moved(err) {
			r.troubled(ctx, err, "Failed to release room lease; it will expire automatically")
		}
		return false
	}
	r.mu.Lock()
	r.recovered[w.lease.Room] = w.lease.Generation
	r.mu.Unlock()
	if len(lost) > 0 {
		log.Info().Str("room", w.lease.Room).Int("replies", len(lost)).
			Msg("Marked orphaned room replies as indeterminate for recovery")
	}
	return true
}

// renew refreshes the room lease when past half its TTL, marking w.lost if expired or superseded.
func (w *worker) renew(ctx context.Context) bool {
	if w.lost {
		return false
	}
	if time.Until(w.lease.Expires) > room.LeaseTTL/2 {
		return true
	}
	renewed, err := w.runtime.store.Renew(ctx, w.lease, room.LeaseTTL)
	switch {
	case err == nil:
		w.lease = renewed
	case gone(err) || errors.Is(err, room.ErrClosed) || !time.Now().Before(w.lease.Expires):
		w.lost = true
		log.Info().Str("room", w.lease.Room).Err(err).Msg("Lost room lease; yielding to new lease owner")
		return false
	default:
		w.runtime.troubled(ctx, err, "Failed to renew room lease; will retry")
	}
	return true
}

// fenced marks w.lost when err indicates lease loss or shutdown.
func (w *worker) fenced(err error) bool {
	if gone(err) || errors.Is(err, room.ErrClosed) {
		w.lost = true
	}
	return w.lost
}

// rest waits out a retry delay, reporting false when ctx ends first so the caller stops instead of retrying into a shutdown.
func rest(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// wait records the earliest non-zero time at which the room should be polled again.
func (w *worker) wait(until time.Time) {
	if w.until.IsZero() || until.Before(w.until) {
		w.until = until
	}
}

// round executes one pass of room preparation, stop completion, lost/stray recovery, and starting the next queued reply.
func (w *worker) round(ctx context.Context) bool {
	r := w.runtime
	w.blocked, w.until = false, time.Time{}
	found, err := r.store.Room(ctx, w.binding.Room, false)
	if err == nil && found.Binding() != w.binding {
		err = room.ErrAuthority
	}
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to read room during worker round")
		}
		return false
	}
	progress, err := r.prepare(ctx, w.binding, false)
	if w.fenced(err) {
		return false
	}
	if w.stops(ctx, found) {
		progress = true
	}
	if w.lost {
		return false
	}
	if w.finds(ctx, found) {
		progress = true
	}
	if !w.lost && w.strays(ctx, found) {
		progress = true
	}
	if w.lost || w.blocked {
		return progress && !w.lost
	}
	if w.next(ctx, found) {
		progress = true
	}
	return progress && !w.lost
}
