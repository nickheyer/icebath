package turns

import (
	"context"
	"errors"

	"github.com/rs/zerolog/log"

	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// limits returns how long a discussion goes before it pauses under the current settings. When the settings allow more than the index
// keeps, it widens the index first, so the index keeps a whole discussion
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

// Prepare prepares the room now in this icebath: it writes the reply outcomes that the log is missing, then queues the next reply or
// records that the discussion came to rest. It leaves a stalled room untouched unless force is set, and a forced preparation that fails
// stalls the room at once. Any icebath may run it, also one that does not run the room replies, because every write it makes is one
// that any icebath may make
func (r *Runtime) Prepare(ctx context.Context, binding room.Binding, force bool) error {
	_, err := r.prepare(ctx, binding, force)
	return err
}

// prepare runs one room preparation at a time in this icebath and records the result: a success clears the noted failures, and a failure
// counts toward the room stall. It reports whether anything was written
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
	// Clearing runs only when failures were noted, so a room that goes well writes nothing
	if !stall.At.IsZero() {
		if err := r.store.Unstall(ctx, binding.Room); err != nil {
			r.troubled(ctx, err, "A room's preparation failure count could not be reset after a success")
		}
	}
	return wrote, nil
}

// advance runs one preparation: it writes the reply outcomes that the log is missing, each fenced on the snapshot position, then queues
// the next reply or records the end of the discussion, fenced on the same position. A write that finds the log moved reads the room
// again, a few times at most. A write that lands reads the room again as often as needed, because each landed write leaves less to write
func (r *Runtime) advance(ctx context.Context, binding room.Binding) (bool, error) {
	limits, err := r.limits(ctx)
	if err != nil {
		return false, err
	}
	wrote, clashes := false, 0
	for {
		// The room is read before the index, so the snapshot never lags behind the room read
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

// step reports how one preparation step ended
type step int

const (
	// stepNone wrote nothing, because nothing was left to write
	stepNone step = iota
	// stepWrote wrote something, so the room is read again for the next step
	stepWrote
	// stepClashed found the log or the room moved before a fenced write landed, so the room is read again
	stepClashed
)

// revised reports a clash when the room revision moved between the room read and the snapshot, such as by a roster edit, so that the
// policy plans with the roster that the room seats at the end of the snapshot. A message that landed in between moves only the log,
// which the policy reads from the snapshot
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

// publish writes the reply outcomes that the log is missing: for each task the reply that it posted and then its outcome, every event
// fenced on the snapshot position, because a newer user message changes the outcome that the log records. The policy judges every event
// under the roster that the room seated when the event was written. An event already in the log stays where it is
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
	}
	if wrote {
		return stepWrote, nil
	}
	return stepNone, nil
}

// plan queues the next reply that the room owes or records that its discussion came to rest, unless a reply is still to come: one that
// waits, runs or is being stopped. The policy plans only from the log, so while a reply waits, the outcome for another reply that lands
// meanwhile would make it plan that member a second reply. A deferred reply is in the log, so the discussion continues past it. A lost
// reply plans again as the same task, which queues nothing, and no reply starts before it is found. The policy judges every snapshot
// event under the roster that the room seated when the event was written. It plans under the room settings saved before the message of
// the discussion. A message the router call routes starts the call and writes nothing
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
		// A reply planned again while its task is not over is that task, and nothing is written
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
			Msg("Queued a room's next reply")
		return stepWrote, nil
	case policy.Rest:
		_, replayed, err := r.store.Append(ctx, decision.Draft)
		switch {
		// An event already in the log was written after the snapshot, which the next room read shows
		case clashed(err) || err == nil && replayed:
			return stepClashed, nil
		case err != nil:
			return stepNone, err
		}
		return stepWrote, nil
	case policy.Route:
		// The router call runs on its own, writes its pick and wakes the rooms, so nothing is written here meanwhile
		r.route(ctx, found, shot, settings, decision)
	}
	return stepNone, nil
}

// clashed reports whether a fenced write found the log moved, which reading the room again mends. A message with files that are not
// committed to it is a different failure
func clashed(err error) bool {
	return errors.Is(err, room.ErrChanged) && !errors.Is(err, room.ErrFiles)
}

// passing reports whether a later try fixes a preparation failure without the user, so the failure does not count toward the room
// stall: a busy file, a log that moved, a room that is gone or hosted elsewhere by now, a lease taken by another run, and icebath
// stopping
func passing(err error) bool {
	for _, kind := range []error{room.ErrBusy, room.ErrAuthority, room.ErrNoRoom, room.ErrLeaseHeld, room.ErrStaleLease, room.ErrClosed,
		context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, kind) {
			return true
		}
	}
	return clashed(err)
}

// failed records that the room preparation failed: a forced try stalls the room at once, and any other failure counts toward the room
// stall. When this failure stalls the room, the room log records the stall once
func (r *Runtime) failed(ctx context.Context, binding room.Binding, cause error, force bool) {
	if ctx.Err() != nil || errors.Is(cause, room.ErrClosed) || errors.Is(cause, room.ErrNoRoom) {
		return
	}
	why := strs.Full(cause.Error())
	if force {
		if err := r.store.Stall(ctx, binding.Room, why); err != nil {
			r.troubled(ctx, err, "A room whose preparation failed again could not be noted as stalled")
		}
		return
	}
	stalled, err := r.store.Failed(ctx, binding.Room, why, !passing(cause))
	if err != nil {
		r.troubled(ctx, err, "A room preparation failure could not be recorded")
		return
	}
	if passing(cause) {
		log.Debug().Str("room", binding.Room).Err(cause).Msg("A room could not be prepared this time, which the next look tries again")
		return
	}
	log.Warn().Str("room", binding.Room).Bool("stalled", stalled).Err(cause).Msg("A room could not be prepared")
	if stalled {
		r.outage(ctx, binding, why)
	}
}

// outage records in the room log that the members could not get their replies, unless the newest log event already records that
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
		r.troubled(ctx, err, "A room's stall could not be written to its log")
	}
}
