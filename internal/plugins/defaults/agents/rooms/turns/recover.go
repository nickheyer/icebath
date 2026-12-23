package turns

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// live reports whether a run for origin is currently executing on profile.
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

// record returns the most recent completed runner record for origin on profile, or false if none exists.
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

// tidy removes temporary input files and binds/records the session for an externally finished or abandoned task.
func (w *worker) tidy(ctx context.Context, found room.Room, member room.Member, task room.Task, session string) {
	r := w.runtime
	if err := files.Clear(r.config, task); err != nil {
		log.Warn().Str("room", found.ID).Str("task", task.Task).Err(err).Msg("Failed to clean up input files for finished reply")
	}
	if session == "" || member.ID == "" {
		return
	}
	seated, err := r.store.Session(ctx, found.ID, member.ID)
	if err == nil && seated != session {
		if err = r.bind(ctx, found, member, session); errors.Is(err, room.ErrOwner) {
			log.Warn().Str("room", found.ID).Str("member", member.ID).Str("session", session).
				Msg("Session is bound to another room seat; skipping member session update")
			return
		}
		if err == nil {
			err = r.store.Seat(ctx, found.ID, member.ID, session)
		}
	}
	if err != nil && !w.fenced(err) {
		r.troubled(ctx, err, "Failed to record member session for room")
	}
}

// stops cancels active runs for stopping tasks and resolves them once stopped (or settles if the run already completed normally).
// Returns whether any task transitioned.
func (w *worker) stops(ctx context.Context, found room.Room) bool {
	r := w.runtime
	stopping, err := r.store.Tasks(ctx, found.ID, room.Stopping)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to list stopping replies for room")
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
			if !rest(ctx, activePoll) || !w.renew(ctx) {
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
		// Runs that exited normally (not stopped or interrupted) finished before the stop took effect.
		if kept && record.State != runner.Stopped && record.State != runner.Interrupted {
			ruled, err := r.judge(ctx, found, member, task, record.Reply, record.Session)
			if err != nil {
				if !w.fenced(err) {
					r.troubled(ctx, err, "Failed to determine outcome for reply that finished while stopping")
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

// finds resolves indeterminate tasks by checking live runs and recent run records, deferring after grace or when all candidate hosts are gone.
// Returns whether any task transitioned.
func (w *worker) finds(ctx context.Context, found room.Room) bool {
	r := w.runtime
	lost, err := r.store.Tasks(ctx, found.ID, room.Indeterminate)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to list indeterminate replies for room")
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
					r.troubled(ctx, err, "Failed to determine outcome for lost reply")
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

// strays resolves tasks marked running under this lease that are no longer tracked by any local worker attempt.
// Returns whether any task transitioned.
func (w *worker) strays(ctx context.Context, found room.Room) bool {
	r := w.runtime
	running, err := r.store.Tasks(ctx, found.ID, room.Running)
	if err != nil {
		if !w.fenced(err) {
			r.troubled(ctx, err, "Failed to list running replies for room")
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
					r.troubled(ctx, err, "Failed to determine outcome for stray running reply")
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

// followed reports whether a local worker is currently tracking an attempt for origin.
func (r *Runtime) followed(origin string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts[origin] != nil
}

// ruling builds the store transition corresponding to a judged run outcome.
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
		// Record a failure if the room rejects an oversized or invalid settled reply.
		if errors.Is(err, room.ErrInvalid) && ruled.outcome == room.Settled {
			_, err = r.store.Resolve(ctx, task.Identity, w.binding, task.Generation, task.Cancels, "resolve:"+record.ID, room.Failed,
				failure(strs.Full(err.Error()), "", 0).result)
		}
		return err
	}
}

// moves executes a recovery store transition once, blocking the room on unexpected errors and returning true on success.
func (w *worker) moves(ctx context.Context, found room.Room, task room.Task, how string, move func() error) bool {
	err := move()
	switch {
	case err == nil:
		log.Info().Str("room", found.ID).Str("member", task.Work.Member).Str("task", task.Task).Int64("try", task.Generation).
			Str("came", how).Msg("Recovered orphaned room reply")
		return true
	case w.fenced(err) || moved(err):
	default:
		w.runtime.troubled(ctx, err, "Failed to resolve orphaned room reply")
		w.blocked = true
	}
	return false
}
