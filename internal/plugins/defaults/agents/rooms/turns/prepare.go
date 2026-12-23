package turns

import (
	"context"
	"errors"

	"github.com/rs/zerolog/log"

	roomsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// limits returns the configured discussion limits, widening the snapshot index capacity if needed.
func (r *Runtime) limits(ctx context.Context) (policy.Limits, error) {
	limits := policy.Limits{Rounds: r.config.GetInt(roomsconfig.MaxRounds), Messages: r.config.GetInt(roomsconfig.MaxMessages)}
	capacity := limits.Capacity()
	r.mu.Lock()
	widened := r.widened
	r.mu.Unlock()
	if capacity <= widened {
		return limits, nil
	}
	if _, err := r.store.Widen(ctx, capacity); err != nil {
		return limits, err
	}
	r.mu.Lock()
	r.widened = max(r.widened, capacity)
	r.mu.Unlock()
	return limits, nil
}

// Prepare writes missing reply outcomes and queues the next reply or settles the discussion.
// Skips stalled rooms unless force is true; safe to call from any instance.
func (r *Runtime) Prepare(ctx context.Context, binding room.Binding, force bool) error {
	_, err := r.prepare(ctx, binding, force)
	return err
}

// prepare runs one serialized room preparation, updating stall state on failure or clearing prior failure counts on success.
func (r *Runtime) prepare(ctx context.Context, binding room.Binding, force bool) (bool, error) {
	lock := r.gateOf(binding.Room)
	lock.Lock()
	defer lock.Unlock()
	stall, err := r.store.Stalled(ctx, binding.Room)
	if err != nil {
		return false, err
	}
	if stall.Stalled && !force {
		return false, nil
	}
	wrote, err := r.advance(ctx, binding)
	if err != nil {
		r.failed(ctx, binding, err, force)
		return wrote, err
	}
	// Clear stall state only when prior failures were recorded.
	if !stall.At.IsZero() {
		if err := r.store.Unstall(ctx, binding.Room); err != nil {
			r.troubled(ctx, err, "Failed to clear room preparation failure count after success")
		}
	}
	return wrote, nil
}

// advance loops through publish and plan steps until nothing remains, retrying concurrently modified writes up to appendTries.
func (r *Runtime) advance(ctx context.Context, binding room.Binding) (bool, error) {
	limits, err := r.limits(ctx)
	if err != nil {
		return false, err
	}
	wrote, clashes := false, 0
	for {
		// Read the room before its snapshot so the snapshot is never behind the room state.
		found, err := r.store.Room(ctx, binding.Room, false)
		if err != nil {
			return wrote, err
		}
		if found.Binding() != binding {
			return wrote, room.ErrAuthority
		}
		shot, err := r.store.Snapshot(ctx, binding.Room)
		if err != nil {
			return wrote, err
		}
		came, err := r.revised(ctx, found, shot)
		if err == nil && came == stepNone {
			came, err = r.publish(ctx, found, shot)
		}
		if err == nil && came == stepNone {
			came, err = r.plan(ctx, found, shot, limits)
		}
		switch {
		case err != nil:
			return wrote, err
		case came == stepNone:
			return wrote, nil
		case came == stepWrote:
			wrote, clashes = true, 0
		case clashes+1 >= appendTries:
			return wrote, room.ErrChanged
		default:
			clashes++
		}
	}
}

// step reports the outcome of a single preparation step.
type step int

const (
	// stepNone indicates no writes were needed.
	stepNone step = iota
	// stepWrote indicates a write succeeded and preparation should re-read and continue.
	stepWrote
	// stepClashed indicates a fenced write conflicted with a concurrent update and should retry.
	stepClashed
)

// revised detects if the room revision changed between reading the room and its snapshot (for example via a roster edit).
func (r *Runtime) revised(ctx context.Context, found room.Room, shot room.Snapshot) (step, error) {
	if shot.Through == found.Latest {
		return stepNone, nil
	}
	again, err := r.store.Room(ctx, found.ID, false)
	if err != nil {
		return stepNone, err
	}
	if again.Revision != found.Revision {
		return stepClashed, nil
	}
	return stepNone, nil
}

// publish appends unpublished task replies and outcomes fenced on the snapshot position using historical event rosters.
func (r *Runtime) publish(ctx context.Context, found room.Room, shot room.Snapshot) (step, error) {
	owed, err := r.store.Unpublished(ctx, found.ID)
	if err != nil {
		return stepNone, err
	}
	latest, wrote := shot.Through, false
	for _, task := range owed {
		events, err := r.store.TaskEvents(ctx, task)
		if err != nil {
			return stepNone, err
		}
		rosters, err := r.store.Rosters(ctx, found.ID, events)
		if err != nil {
			return stepNone, err
		}
		drafts, err := policy.Publish(found, task, events, rosters)
		if err != nil {
			return stepNone, err
		}
		for _, draft := range drafts {
			draft.After, draft.Fenced = latest, true
			event, replayed, err := r.store.Append(ctx, draft)
			switch {
			case clashed(err):
				return stepClashed, nil
			case err != nil:
				return stepNone, err
			case !replayed:
				latest, wrote = event.Seq, true
			}
		}
		// The tool record is for the people reading the room, so a refusal leaves it out and never fails the reply.
		if record, ok := policy.Record(found, task, drafts); ok {
			event, replayed, err := r.store.Append(ctx, record)
			switch {
			case err != nil:
				log.Debug().Str("room", found.ID).Str("task", task.Task).Err(err).Msg("Left the tool record out of the room log")
			case !replayed:
				latest, wrote = event.Seq, true
			}
		}
	}
	if wrote {
		return stepWrote, nil
	}
	return stepNone, nil
}

// plan queues the next reply, records discussion settlement, or triggers async routing when no task is queued, running, or stopping.
func (r *Runtime) plan(ctx context.Context, found room.Room, shot room.Snapshot, limits policy.Limits) (step, error) {
	coming, err := r.store.Tasks(ctx, found.ID, room.Queued, room.Running, room.Stopping)
	if err != nil || len(coming) > 0 {
		return stepNone, err
	}
	decision, settings, err := r.planned(ctx, found, shot, limits)
	if err != nil {
		return stepNone, err
	}
	switch decision.Kind {
	case policy.Admit:
		// Skip if the task is already active or pending.
		if _, err := r.store.Task(ctx, decision.Identity); !errors.Is(err, room.ErrNoTask) {
			return stepNone, err
		}
		_, err := r.store.Admit(ctx, decision.Identity, decision.Work, shot.Through)
		switch {
		case clashed(err):
			return stepClashed, nil
		case err != nil:
			return stepNone, err
		}
		log.Debug().Str("room", found.ID).Str("task", decision.Identity.Task).Str("member", decision.Work.Member).
			Msg("Queued next room reply")
		return stepWrote, nil
	case policy.Rest:
		_, replayed, err := r.store.Append(ctx, decision.Draft)
		switch {
		// Treat replayed events as clashes since they were appended after the snapshot.
		case clashed(err) || err == nil && replayed:
			return stepClashed, nil
		case err != nil:
			return stepNone, err
		}
		return stepWrote, nil
	case policy.Route:
		// Automatic routing runs asynchronously and wakes rooms once its selection is appended.
		r.route(ctx, found, shot, settings, decision)
	}
	return stepNone, nil
}

// clashed reports whether err indicates a concurrent log change rather than missing file commitments.
func clashed(err error) bool {
	return errors.Is(err, room.ErrChanged) && !errors.Is(err, room.ErrFiles)
}

// passing reports whether err is transient and should not count toward stalling the room.
func passing(err error) bool {
	for _, kind := range []error{room.ErrBusy, room.ErrAuthority, room.ErrNoRoom, room.ErrLeaseHeld, room.ErrStaleLease, room.ErrClosed,
		context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, kind) {
			return true
		}
	}
	return clashed(err)
}

// failed records a preparation failure toward stalling the room (or stalls immediately if forced).
func (r *Runtime) failed(ctx context.Context, binding room.Binding, cause error, force bool) {
	if ctx.Err() != nil || errors.Is(cause, room.ErrClosed) || errors.Is(cause, room.ErrNoRoom) {
		return
	}
	why := strs.Full(cause.Error())
	if force {
		if err := r.store.Stall(ctx, binding.Room, why); err != nil {
			r.troubled(ctx, err, "Failed to mark room stalled after forced retry")
		}
		return
	}
	stalled, err := r.store.Failed(ctx, binding.Room, why, !passing(cause))
	if err != nil {
		r.troubled(ctx, err, "Failed to record room preparation failure")
		return
	}
	if passing(cause) {
		log.Debug().Str("room", binding.Room).Err(cause).Msg("Transient room preparation failure; will retry on next poll")
		return
	}
	log.Warn().Str("room", binding.Room).Bool("stalled", stalled).Err(cause).Msg("Room preparation failed")
	if stalled {
		r.outage(ctx, binding, why)
	}
}

// outage appends an outage event to the room log when preparation stalls, unless the latest event is already an outage.
func (r *Runtime) outage(ctx context.Context, binding room.Binding, why string) {
	found, err := r.store.Room(ctx, binding.Room, false)
	if err == nil && found.Latest > 0 {
		var page room.Page
		if page, err = r.store.Events(ctx, binding.Room, found.Latest-1, 1, false); err == nil && len(page.Events) == 1 && !page.More {
			if _, told := page.Events[0].Payload.(room.Outage); told {
				return
			}
		}
		if err == nil {
			found.Latest = page.Latest
		}
	}
	if err == nil {
		_, _, err = r.store.Append(ctx, policy.Outage(found, found.Latest, "Members could not be woken: "+why))
	}
	if err != nil {
		r.troubled(ctx, err, "Failed to append room outage event")
	}
}
