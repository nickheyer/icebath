package turns

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Whether a run of the try of the origin goes on now, in this icebath or another of this computer
func (r *Runtime) live(profile, origin string) bool {
	if profile == "" {
		return false
	}
	for _, record := range r.host.Live(profile) {
		if record.Source == room.Source && record.Origin == origin {
			return true
		}
	}
	return false
}

// The newest run of the try of the origin that ended, as its profile keeps it. false when it keeps none
func (r *Runtime) record(profile, origin string) (runner.Record, bool) {
	if profile == "" {
		return runner.Record{}, false
	}
	for _, record := range r.host.Recent(profile) {
		if record.Source == room.Source && record.Origin == origin {
			return record, true
		}
	}
	return runner.Record{}, false
}

// Leaves nothing behind of a run this worker did not follow to its end: the files handed to its reply removed, and the session it
// was in noted for its member where the room does not have it yet, so the member answers there next and the session ends with the room.
// The session is bound to the member's seat first, and one that serves another seat is not noted
func (w *worker) tidy(ctx context.Context, found room.Room, member room.Member, task room.Task, session string) {
	r := w.runtime
	if err := files.Clear(r.config, task); err != nil {
		log.Warn().Str("room", found.ID).Str("task", task.Task).Err(err).Msg("A finished reply's input files were not cleaned up")
	}
	if session == "" || member.ID == "" {
		return
	}
	seated, err := r.store.Session(ctx, found.ID, member.ID)
	if err == nil && seated != session {
		if err = r.bind(ctx, found, member, session); errors.Is(err, room.ErrOwner) {
			log.Warn().Str("room", found.ID).Str("member", member.ID).Str("session", session).
				Msg("The session a member of a room answered in serves another seat, so it was not noted for the member")
			return
		}
		if err == nil {
			err = r.store.Seat(ctx, found.ID, member.ID, session)
		}
	}
	if err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "The session a member of a room answered in could not be noted")
	}
}

// Finishes the stops asked of the replies of the room: the run of each is asked to stop wherever it goes on, a few times, and once
// none goes on any more the reply is cancelled, or settled all the same when its run ended by itself before the stop reached it. A
// run that still goes on leaves the room blocked for the next look, and so does a reply with no run and no record of one while a home
// that may run its try lives and the grace for a record of its run is not over, as that home may be about to start the run. Whether a
// reply was moved
func (w *worker) stops(ctx context.Context, found room.Room) bool {
	r := w.runtime
	stopping, err := r.store.Tasks(ctx, found.ID, room.Stopping)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "A room's stopping replies could not be listed")
		}
		return false
	}
	did := false
	for _, task := range stopping {
		member, _ := found.Member(task.Work.Member)
		if member.Remote() {
			if w.stopRemote(ctx, found, member, task) {
				did = true
			}
			continue
		}
		origin := room.Origin(task.Identity, task.Generation)
		running := r.live(member.Profile, origin)
		for try := 0; running && try < stopTries && !r.stopping(); try++ {
			r.host.CancelOf(member.Profile, room.Source, origin, stopWhy)
			time.Sleep(activePoll)
			if !w.renew(ctx) {
				return did
			}
			running = r.live(member.Profile, origin)
		}
		if running {
			w.blocked = true
			continue
		}
		record, kept := r.record(member.Profile, origin)
		if !kept && time.Since(task.Updated) < r.grace {
			if _, alive := r.reachable(ctx, found.ID, task.Work.Member, task); alive {
				w.blocked = true
				continue
			}
		}
		how := room.Cancelled
		move := func() error {
			_, err := r.store.CompleteStop(ctx, task.Identity, task.Cancel, task.Cancels)
			return err
		}
		// A run that ended by itself, done or failed, came to its end before the stop reached it. One the icebath running it left cut off
		// did not
		if kept && record.State != runner.Stopped && record.State != runner.Interrupted {
			ruled, err := r.judge(ctx, found, member, task, record.Reply, record.Session)
			if err != nil {
				if !w.fenced(err) {
					r.troubled(ctx, err, "The outcome for a reply that ended while stopping could not be determined")
				}
				w.blocked = true
				continue
			}
			if !ruled.again && ruled.off == "" {
				how = ruled.outcome
				move = func() error {
					_, err := r.store.SettleStopping(ctx, task.Identity, w.lease, task.Generation, task.Cancels, "resolve:"+record.ID,
						ruled.outcome, ruled.result)
					return err
				}
			}
		}
		if !w.moves(ctx, found, task, how, move) {
			continue
		}
		did = true
		w.tidy(ctx, found, member, task, record.Session)
	}
	return did
}

// Looks for the replies of the room that were lost, each by the run of its try: one that still goes on somewhere leaves the room
// blocked. One that ended is ended by what its run says, back in the queue when it was cut off. And one no run is found of is put
// off once the grace for a record of it to show is over, or at once when homes that may run its try are known and none of them lives
// any more, as no record can show then. Whether a reply was moved
func (w *worker) finds(ctx context.Context, found room.Room) bool {
	r := w.runtime
	lost, err := r.store.Tasks(ctx, found.ID, room.Indeterminate)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "A room's lost replies could not be listed")
		}
		return false
	}
	did := false
	for _, task := range lost {
		member, _ := found.Member(task.Work.Member)
		if member.Remote() {
			if w.findRemote(ctx, found, member, task) {
				did = true
			}
			if w.lost {
				return did
			}
			continue
		}
		origin := room.Origin(task.Identity, task.Generation)
		if r.live(member.Profile, origin) {
			w.blocked = true
			continue
		}
		record, kept := r.record(member.Profile, origin)
		how, session := room.Deferred, ""
		move := func() error {
			_, err := r.store.Defer(ctx, task.Identity, w.lease, task.Generation, task.Cancels, unknownWhy)
			return err
		}
		switch {
		case kept:
			ruled, err := r.judge(ctx, found, member, task, record.Reply, record.Session)
			if err != nil {
				if !w.fenced(err) {
					r.troubled(ctx, err, "A lost reply's outcome could not be determined")
				}
				w.blocked = true
				continue
			}
			how, session, move = w.ruling(ctx, task, record, ruled)
		case time.Since(cmp.Or(task.Lost, task.Updated)) < r.grace:
			if known, alive := r.reachable(ctx, found.ID, task.Work.Member, task); !known || alive {
				w.blocked = true
				continue
			}
		}
		if !w.moves(ctx, found, task, how, move) {
			continue
		}
		did = true
		w.tidy(ctx, found, member, task, session)
	}
	return did
}

// Ends the replies that stand as running under this very lease while no worker follows a run of them: a reply whose end could not be
// written before its worker went on, which no later holder would find, as the lease it ran under still holds. One whose run still
// goes on leaves the room blocked. One whose run ended is ended by what the run says, put off when the run was cut off time after time
// or the member check refused its member. Any other goes back to the queue. Whether a reply was moved
func (w *worker) strays(ctx context.Context, found room.Room) bool {
	r := w.runtime
	running, err := r.store.Tasks(ctx, found.ID, room.Running)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "A room's running replies could not be listed")
		}
		return false
	}
	did := false
	for _, task := range running {
		origin := room.Origin(task.Identity, task.Generation)
		if task.RunAuthority != w.lease.Authority || task.RunProcess != w.lease.Process || task.RunLease != w.lease.Generation ||
			r.followed(origin) {
			continue
		}
		member, _ := found.Member(task.Work.Member)
		if member.Remote() {
			if w.strayRemote(ctx, found, member, task) {
				did = true
			}
			if w.lost {
				return did
			}
			continue
		}
		if r.live(member.Profile, origin) {
			w.blocked = true
			continue
		}
		try := room.Attempt{Identity: task.Identity, Lease: w.lease, Generation: task.Generation, Cancels: task.Cancels}
		how, session := room.Queued, ""
		move := func() error {
			_, err := r.store.RequeueRunning(ctx, try)
			return err
		}
		if record, kept := r.record(member.Profile, origin); kept {
			ruled, err := r.judge(ctx, found, member, task, record.Reply, record.Session)
			if err != nil {
				if !w.fenced(err) {
					r.troubled(ctx, err, "The outcome for a reply with an unwritten end could not be determined")
				}
				w.blocked = true
				continue
			}
			session = record.Session
			switch {
			case ruled.off != "":
				how = room.Deferred
				move = func() error {
					_, err := r.store.DeferRunning(ctx, try, ruled.off)
					return err
				}
			case !ruled.again:
				how = ruled.outcome
				move = func() error {
					_, err := r.store.Settle(ctx, try, "resolve:"+record.ID, ruled.outcome, ruled.result)
					return err
				}
			}
		}
		if !w.moves(ctx, found, task, how, move) {
			continue
		}
		did = true
		w.tidy(ctx, found, member, task, session)
	}
	return did
}

// Whether a worker of this icebath follows a run of the try of the origin
func (r *Runtime) followed(origin string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts[origin] != nil
}

// The move that ends a lost reply by what its run came to, with how it leaves the reply and the session its run was in
func (w *worker) ruling(ctx context.Context, task room.Task, record runner.Record, ruled verdict) (string, string, func() error) {
	r := w.runtime
	switch {
	case ruled.again:
		return room.Queued, record.Session, func() error {
			_, err := r.store.Requeue(ctx, task.Identity, w.binding, task.Generation, task.Cancels)
			return err
		}
	case ruled.off != "":
		return room.Deferred, record.Session, func() error {
			_, err := r.store.Defer(ctx, task.Identity, w.lease, task.Generation, task.Cancels, ruled.off)
			return err
		}
	}
	return ruled.outcome, record.Session, func() error {
		_, err := r.store.Resolve(ctx, task.Identity, w.binding, task.Generation, task.Cancels, "resolve:"+record.ID, ruled.outcome,
			ruled.result)
		// A reply the room can't keep as it came has failed for that
		if errors.Is(err, room.ErrInvalid) && ruled.outcome == room.Settled {
			_, err = r.store.Resolve(ctx, task.Identity, w.binding, task.Generation, task.Cancels, "resolve:"+record.ID, room.Failed,
				failure(strs.Full(err.Error()), "", 0).result)
		}
		return err
	}
}

// Makes the move of a reply this worker did not run, once. false when it did not land, a reply moved by another hand first left as
// it is and any other failure leaving the room blocked for the next look
func (w *worker) moves(ctx context.Context, found room.Room, task room.Task, how string, move func() error) bool {
	err := move()
	switch {
	case err == nil:
		log.Info().Str("room", found.ID).Str("member", task.Work.Member).Str("task", task.Task).Int64("try", task.Generation).
			Str("came", how).Msg("A room reply that was left running by its runner was ended")
		return true
	case w.fenced(err) || moved(err):
	default:
		w.runtime.troubled(ctx, err, "A room reply that was left running by its runner could not be ended")
		w.blocked = true
	}
	return false
}
