package turns

import (
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// The work on one room under its lease, by one goroutine: nothing else of this icebath writes the moves of the replies of the room
// while it goes
type worker struct {
	runtime *Runtime
	binding room.Binding
	// Lease the room is held under, renewed at half its time
	lease room.Lease
	// The lease is another's by now, the room changed hands or is gone: nothing more is written for the room
	lost bool
	// Something of the room waits on what this icebath can't hurry, such as a run elsewhere that is being stopped
	blocked bool
	// When the room is worth another look at the earliest, zero for the next look
	until time.Time
	// Something was done for the room in a round, and how often the rooms had been woken as the last round began
	did  bool
	seen int64
}

// Whether the failure says the lease no longer holds the room: it is another's, was let go or ran out, the room changed hands, or
// the room is gone
func gone(err error) bool {
	return errors.Is(err, room.ErrStaleLease) || errors.Is(err, room.ErrAuthority) || errors.Is(err, room.ErrNoRoom)
}

// Whether the failure says the reply moved on by another hand before a change fenced on how it stood, or that its room is no longer
// this worker's: nothing is left for this worker to do with the reply
func moved(err error) bool {
	return gone(err) || errors.Is(err, room.ErrStaleTask) || errors.Is(err, room.ErrTransition) || errors.Is(err, room.ErrNoTask) ||
		errors.Is(err, room.ErrTaskTaken) || errors.Is(err, room.ErrClosed)
}

// Works on the room until nothing is left to do there for now: takes its lease, which another icebath holding it ends at once, looks
// over what an earlier holder left running, then goes round by round. The lease is let go at the end unless it was lost
func (r *Runtime) work(binding room.Binding) {
	w := &worker{runtime: r, binding: binding, seen: r.woken()}
	// A room nothing could be done for, as one another icebath runs, or that waits on what can't be hurried, is looked at again at
	// the idle poll at the earliest
	defer func() {
		if (w.blocked || !w.did) && w.until.IsZero() {
			w.until = time.Now().Add(r.idle)
		}
		r.leave(binding.Room, w.until, w.seen)
	}()
	ctx := context.Background()
	lease, err := r.store.Acquire(ctx, binding, r.process, room.LeaseTTL)
	switch {
	case errors.Is(err, room.ErrLeaseHeld) || gone(err):
		return
	case err != nil:
		r.troubled(ctx, err, "The lease of a room could not be taken")
		return
	}
	w.lease = lease
	if !w.recover(ctx) {
		return
	}
	for !r.stopping() && w.renew(ctx) {
		w.seen = r.woken()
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
		r.troubled(ctx, err, "The lease of a room could not be let go, so it runs out by itself")
	}
}

// Marks the replies an earlier holder of the room left running as lost, once for each lease this icebath takes of the room; false
// when the lease was lost or the look failed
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
		r.troubled(ctx, err, "The replies an earlier holder of a room left running could not be looked over")
		if err := r.store.Release(ctx, w.lease); err != nil && !moved(err) {
			r.troubled(ctx, err, "The lease of a room could not be let go, so it runs out by itself")
		}
		return false
	}
	r.mu.Lock()
	r.recovered[w.lease.Room] = w.lease.Generation
	r.mu.Unlock()
	if len(lost) > 0 {
		log.Info().Str("room", w.lease.Room).Int("replies", len(lost)).
			Msg("Replies of a room were left running by the icebath that ran them, so they are looked for where they ran")
	}
	return true
}

// Renews the lease once half its time is over; false once it is lost, which a lease that could not be renewed before it ran out is too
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
		log.Info().Str("room", w.lease.Room).Err(err).Msg("The lease of a room was lost, so its replies are left to the icebath that holds it")
		return false
	default:
		w.runtime.troubled(ctx, err, "The lease of a room could not be renewed, which is tried again")
	}
	return true
}

// Notes that the lease is lost when the failure says so, and whether it does
func (w *worker) fenced(err error) bool {
	if gone(err) || errors.Is(err, room.ErrClosed) {
		w.lost = true
	}
	return w.lost
}

// Has the room looked at again no sooner than the time given, the earliest of the times asked
func (w *worker) wait(until time.Time) {
	if w.until.IsZero() || until.Before(w.until) {
		w.until = until
	}
}

// One round of the work on the room: its preparation unless it stalled, the stops asked of its replies finished, its lost replies
// looked for, and its first waiting reply started and followed to its end. Whether anything was done, so another round is worth it
func (w *worker) round(ctx context.Context) bool {
	r := w.runtime
	w.blocked, w.until = false, time.Time{}
	found, err := r.store.Room(ctx, w.binding.Room, false)
	if err == nil && found.Binding() != w.binding {
		err = room.ErrAuthority
	}
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "A room could not be read to work on it")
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
