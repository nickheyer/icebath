package turns

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/files"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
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

// Halt stops all active and pending work in the room under cancel, ending active discussions and interrupting running tasks.
// Returns the stop event, count of affected replies, and whether cancel was replayed.
func (r *Runtime) Halt(ctx context.Context, binding room.Binding, cancel string) (room.Event, int, bool, error) {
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
		return nil, refuse(room.ErrTransition, "It is not known yet whether that reply finished, so it cannot be retried. Wait for recovery or discard it.")
	case current.Status != room.Deferred:
		return nil, refuse(room.ErrTransition, "That reply is %s and cannot be retried.", current.Status)
	case current.Generation > 0 && r.live(member.Profile, room.Origin(current.Identity, current.Generation)):
		return nil, refuse(room.ErrTransition, "The member is still running its deferred attempt. Stop room work or wait for it to finish, then retry.")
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
		r.interrupt(found, current, goneWhy)
		discarded, err = r.store.ResolveCancel(ctx, current.Identity, binding, generation, cancels, cancel)
	case room.Cancelled:
		if current.Cancel != cancel {
			return room.Task{}, refuse(room.ErrTransition, "That reply was already stopped and cannot be discarded.")
		}
		return current, nil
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
