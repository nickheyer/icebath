package turns

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// preparation is the synthetic task prefix used to retry stalled room preparation.
const preparation = "prepare:"

// refusal wraps a room.Refusal category with a specific error message.
type refusal struct {
	kind *room.Refusal
	text string
}

func (r *refusal) Error() string { return r.text }

// Is reports whether target matches the underlying room refusal category.
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

// refuse constructs a formatted refusal error under kind.
func refuse(kind *room.Refusal, format string, args ...any) error {
	return &refusal{kind: kind, text: fmt.Sprintf(format, args...)}
}

// Halt stops the room's active and pending work that messages before the stop started, under cancel, ending active discussions and
// interrupting running tasks. A replayed cancel keeps the fence of its first request, so work a later message started belongs to that
// message and runs on. Returns the stop event, count of affected replies, and whether cancel was replayed.
func (r *Runtime) Halt(ctx context.Context, binding room.Binding, cancel string) (room.Event, int, bool, error) {
	return r.halt(ctx, binding, cancel, false)
}

// HaltAll stops every active and pending reply of the room under cancel, whichever message started it, as Disband needs before the
// room goes. Returns the stop event, count of affected replies, and whether cancel was replayed.
func (r *Runtime) HaltAll(ctx context.Context, binding room.Binding, cancel string) (room.Event, int, bool, error) {
	return r.halt(ctx, binding, cancel, true)
}

// halt writes the stop fence and stops the replies it covers: those started by messages before the fence, or every reply when all is set.
func (r *Runtime) halt(ctx context.Context, binding room.Binding, cancel string, all bool) (room.Event, int, bool, error) {
	event, replayed, err := r.store.Stop(ctx, binding, cancel)
	if err != nil {
		return room.Event{}, 0, false, err
	}
	found, err := r.store.Room(ctx, binding.Room, false)
	if err != nil {
		return room.Event{}, 0, false, err
	}
	tasks, err := r.store.Tasks(ctx, binding.Room, room.Queued, room.Running, room.Stopping, room.Indeterminate, room.Deferred)
	if err != nil {
		return room.Event{}, 0, false, err
	}
	reached := 0
	for _, task := range tasks {
		if !all && task.Work.Source >= event.Seq {
			continue
		}
		stopped, err := r.stop(ctx, found, task.Identity, cancel)
		if err != nil {
			return room.Event{}, 0, false, err
		}
		if stopped {
			reached++
		}
	}
	return event, reached, replayed, nil
}

// stop transitions a single task to cancelled or stopping and interrupts any running execution, returning false if already finished.
func (r *Runtime) stop(ctx context.Context, found room.Room, identity room.Identity, cancel string) (bool, error) {
	var err error
	for range stopTries {
		var task room.Task
		if task, err = r.store.Task(ctx, identity); err != nil {
			if errors.Is(err, room.ErrNoTask) {
				return false, nil
			}
			return false, err
		}
		switch task.Status {
		case room.Queued:
			_, err = r.store.Cancel(ctx, identity, cancel, task.Cancels)
		case room.Deferred:
			// A deferred task may still have a live run if a prior stop did not complete.
			if _, err = r.store.Cancel(ctx, identity, cancel, task.Cancels); err == nil {
				r.interrupt(found, task, stopWhy)
			}
		case room.Running, room.Indeterminate:
			if _, err = r.store.BeginStop(ctx, identity, cancel, task.Cancels); err == nil {
				r.interrupt(found, task, stopWhy)
			}
		case room.Stopping:
			// Re-interrupt an already-stopping task without rewriting its cancel ID.
			r.interrupt(found, task, stopWhy)
			return true, nil
		default:
			return false, nil
		}
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, room.ErrStaleTask) && !errors.Is(err, room.ErrTransition) {
			return false, err
		}
	}
	return false, err
}

// interrupt cancels a local or remote run for the given task attempt.
func (r *Runtime) interrupt(found room.Room, task room.Task, why string) {
	member, seated := found.Member(task.Work.Member)
	switch {
	case !seated || task.Generation == 0:
	case member.Remote():
		r.interruptRemote(found, member, task, why)
	default:
		r.host.CancelOf(member.Profile, room.Source, room.Origin(task.Identity, task.Generation), why)
	}
}

// pending looks up a task by ID in the room, returning room.ErrNoTask if absent.
func (r *Runtime) pending(ctx context.Context, binding room.Binding, id string) (room.Task, error) {
	tasks, err := r.store.Tasks(ctx, binding.Room)
	if err != nil {
		return room.Task{}, err
	}
	for _, task := range tasks {
		if task.Task == id {
			return task, nil
		}
	}
	return room.Task{}, room.ErrNoTask
}

// fence returns the supplied generation and cancels, or the task's current values if both are zero.
func fence(task room.Task, generation, cancels int64) (int64, int64) {
	if generation == 0 && cancels == 0 {
		return task.Generation, task.Cancels
	}
	return generation, cancels
}

// Retry requeues a deferred reply task or retries stalled room preparation (when task is "prepare:<seq>").
func (r *Runtime) Retry(ctx context.Context, binding room.Binding, task string, generation, cancels int64) (*room.Task, error) {
	if seq, named := strings.CutPrefix(task, preparation); named {
		if _, err := strconv.ParseUint(seq, 10, 63); err != nil {
			return nil, refuse(room.ErrInvalid, "%s is not a valid preparation target. Use prepare:<latest_seq>, e.g. prepare:12.", task)
		}
		stall, err := r.store.Stalled(ctx, binding.Room)
		if err != nil {
			return nil, err
		}
		if !stall.Stalled {
			return nil, refuse(room.ErrTransition, "The room is not stalled, so there is nothing to retry.")
		}
		return nil, r.Prepare(ctx, binding, true)
	}
	found, err := r.store.Room(ctx, binding.Room, false)
	if err != nil {
		return nil, err
	}
	current, err := r.pending(ctx, binding, task)
	if err != nil {
		return nil, err
	}
	member, _ := found.Member(current.Work.Member)
	switch {
	case current.Status == room.Indeterminate:
		return nil, refuse(room.ErrTransition, "It is not known yet whether that reply finished, so it cannot be retried. Wait for icebath "+
			"to recover it, or run /rooms discard %s %s to drop it.", found.ID, cmp.Or(member.Handle, current.Work.Member))
	case current.Status != room.Deferred:
		return nil, refuse(room.ErrTransition, "That reply is %s and cannot be retried.", current.Status)
	case current.Generation > 0 && r.live(member.Profile, room.Origin(current.Identity, current.Generation)):
		return nil, refuse(room.ErrTransition, "The member is still running its deferred attempt. Run /rooms stop %s or wait for the "+
			"attempt to finish, then retry.", found.ID)
	}
	generation, cancels = fence(current, generation, cancels)
	retried, err := r.store.RequeueDeferred(ctx, current.Identity, binding, generation, cancels)
	if err != nil {
		return nil, err
	}
	return &retried, nil
}

// Discard cancels a deferred or indeterminate reply so the discussion can continue without it.
func (r *Runtime) Discard(ctx context.Context, binding room.Binding, task string, generation, cancels int64) (room.Task, error) {
	found, err := r.store.Room(ctx, binding.Room, false)
	if err != nil {
		return room.Task{}, err
	}
	current, err := r.pending(ctx, binding, task)
	if err != nil {
		return room.Task{}, err
	}
	asked := generation
	generation, cancels = fence(current, generation, cancels)
	if asked != 0 && asked != current.Generation {
		return room.Task{}, room.ErrStaleTask
	}
	// Include the generation in the cancel ID so repeated discards on the same attempt remain idempotent.
	cancel := "discard:" + strconv.FormatInt(current.Generation, 10)
	var discarded room.Task
	switch current.Status {
	case room.Deferred:
		// A deferred attempt may still have a live run; interrupt it when discarding.
		r.interrupt(found, current, goneWhy)
		discarded, err = r.store.Cancel(ctx, current.Identity, cancel, cancels)
	case room.Indeterminate:
		var answered bool
		if discarded, answered, err = r.answered(ctx, binding, found, current, generation, cancels); err == nil && !answered {
			r.interrupt(found, current, goneWhy)
			discarded, err = r.store.ResolveCancel(ctx, current.Identity, binding, generation, cancels, cancel)
		}
	case room.Cancelled:
		if current.Cancel != cancel {
			return room.Task{}, refuse(room.ErrTransition, "That reply was already stopped and cannot be discarded.")
		}
		return current, nil
	case room.Settled, room.Failed:
		// A discard replayed for the exact attempt it resolved with the answer its run left returns that outcome again.
		if asked != 0 && asked == current.Generation {
			return current, nil
		}
		return room.Task{}, refuse(room.ErrTransition, "That reply is %s and cannot be discarded.", current.Status)
	default:
		return room.Task{}, refuse(room.ErrTransition, "That reply is %s and cannot be discarded. Stop room work to cancel it.",
			current.Status)
	}
	if err != nil {
		return room.Task{}, err
	}
	if err := files.Clear(r.config, current); err != nil {
		log.Warn().Str("room", found.ID).Str("task", current.Task).Err(err).Msg("Failed to remove input files for discarded reply")
	}
	return discarded, nil
}

// answered resolves a lost local attempt whose run ended with an answer this icebath kept: discarding it settles that answer, as
// recovery would, instead of cancelling a reply that finished. It reports false when no finished run of the attempt is kept, when the
// run was stopped, or when its outcome would queue or put off the reply again.
func (r *Runtime) answered(ctx context.Context, binding room.Binding, found room.Room, task room.Task, generation, cancels int64) (room.Task,
	bool, error) {
	member, seated := found.Member(task.Work.Member)
	if !seated || member.Remote() || task.Generation == 0 {
		return room.Task{}, false, nil
	}
	record, kept := r.record(member.Profile, room.Origin(task.Identity, task.Generation))
	if !kept || record.State == runner.Stopped || record.State == runner.Interrupted {
		return room.Task{}, false, nil
	}
	ruled, err := r.judge(ctx, found, member, task, record.Reply, record.Session)
	if err != nil || ruled.again || ruled.off != "" {
		return room.Task{}, false, err
	}
	settlement := "resolve:" + record.ID
	resolved, err := r.store.Resolve(ctx, task.Identity, binding, generation, cancels, settlement, ruled.outcome, ruled.result)
	// Record a failure when the room refuses an oversized or invalid answer, as recovery does.
	if errors.Is(err, room.ErrInvalid) && ruled.outcome == room.Settled {
		resolved, err = r.store.Resolve(ctx, task.Identity, binding, generation, cancels, settlement, room.Failed,
			failure(strs.Full(err.Error()), "", 0).result)
	}
	if err != nil {
		return room.Task{}, false, err
	}
	log.Info().Str("room", found.ID).Str("member", member.ID).Str("task", task.Task).Int64("try", task.Generation).Str("run", record.ID).
		Str("came", resolved.Status).Msg("Discarded room reply resolved with the answer its run left")
	return resolved, true, nil
}
