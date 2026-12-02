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

// How long a discussion goes before it pauses, as the settings have it now, the index made to hold as much of one discussion as that
// takes whenever the settings ask for more than it was last made to hold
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

// Prepares the room now, in this icebath: what ended of its replies is written to its log, then its next reply is queued or its
// discussion told at rest. A stalled room is left alone unless force is set, and a forced preparation that fails stalls the room at
// once. Safe from an icebath that does not run the replies of the room: every write is one any icebath may make
func (r *Runtime) Prepare(ctx context.Context, binding room.Binding, force bool) error {
	_, err := r.prepare(ctx, binding, force)
	return err
}

// Prepares the room, one preparation of it at a time in this icebath, and notes how it went: its failures forgotten once it went
// well, a failure counted toward its stall. Whether anything was written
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
	// Failures are forgotten only where some were noted, so a room that goes well is written nothing
	if !stall.At.IsZero() {
		if err := r.store.Unstall(ctx, binding.Room); err != nil {
			r.troubled(ctx, err, "The failures of the preparation of a room could not be forgotten once it went well")
		}
	}
	return wrote, nil
}

// One preparation: the outcomes not yet in the log written, each on the log it was worked out from, then the next reply queued or
// the discussion told at rest, both on the log they were planned from. A write that found the log moved on has the room read again,
// a few times; a write that landed has it read again as often as it takes, since each one leaves less to write
func (r *Runtime) advance(ctx context.Context, binding room.Binding) (bool, error) {
	limits, err := r.limits(ctx)
	if err != nil {
		return false, err
	}
	wrote, clashes := false, 0
	for {
		// The room is read before the index is, so the index never lags the room it is planned for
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
		came, err := r.publish(ctx, found, shot)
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

// What one step of a preparation came to
type step int

const (
	// Nothing was left to write
	stepNone step = iota
	// Something was written, so the room is read again for what comes after it
	stepWrote
	// The log moved on before a write fenced on it landed, so the room is read again
	stepClashed
)

// Writes how the replies that ended or were put off came out, as far as the log does not tell it yet: for each the reply it posted
// and then its outcome, every event fenced on the log as it stood when the events were worked out, as a newer message of the person
// changes what is told of a reply. An event the log holds already is left where it is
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
		drafts, err := policy.Publish(found, task, events)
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

// Queues the next reply the room owes, or writes that its discussion came to rest, unless a reply of the room is still to come: one
// that waits, runs or is being stopped. The policy plans from the log alone, so while a reply waits, the outcome of another that
// lands meanwhile would have it plan that member a second reply. A reply put off is told in the log, so the discussion goes on past
// it; one that was lost is planned again as the same reply, which queues nothing, and no reply starts before it is found
func (r *Runtime) plan(ctx context.Context, found room.Room, shot room.Snapshot, limits policy.Limits) (step, error) {
	coming, err := r.store.Tasks(ctx, found.ID, room.Queued, room.Running, room.Stopping)
	if err != nil || len(coming) > 0 {
		return stepNone, err
	}
	decision, err := policy.Plan(found, shot, limits)
	if err != nil {
		return stepNone, err
	}
	switch decision.Kind {
	case policy.Admit:
		// The reply planned again while its task is not over is that task, and nothing is written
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
			Msg("Queued the next reply of a room")
		return stepWrote, nil
	case policy.Rest:
		_, replayed, err := r.store.Append(ctx, decision.Draft)
		switch {
		// An event the log holds already was written since the index was read, which reading the room again shows
		case clashed(err) || err == nil && replayed:
			return stepClashed, nil
		case err != nil:
			return stepNone, err
		}
		return stepWrote, nil
	}
	return stepNone, nil
}

// Whether a write fenced on the log found the log moved on, which reading the room again mends; files of a message that are not
// kept for it are no such thing
func clashed(err error) bool {
	return errors.Is(err, room.ErrChanged) && !errors.Is(err, room.ErrFiles)
}

// Whether a failure of a preparation is one no later try needs the person for, so it does not count toward the stall of the room: the
// file busy, the log moved on, the room gone or hosted elsewhere by now, the lease another's, icebath stopping
func passing(err error) bool {
	for _, kind := range []error{room.ErrBusy, room.ErrAuthority, room.ErrNoRoom, room.ErrLeaseHeld, room.ErrStaleLease, room.ErrClosed,
		context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, kind) {
			return true
		}
	}
	return clashed(err)
}

// Notes that the preparation of the room failed: the room stalled at once when the person asked for the try, else the failure
// counted toward its stall, and the room told once in its log when this failure stalls it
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
		r.troubled(ctx, err, "A failure of the preparation of a room could not be noted")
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

// Tells the room in its log that its members could not be given their replies, unless the newest event of the log tells it already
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
		r.troubled(ctx, err, "A room that stalled could not be told so in its log")
	}
}
