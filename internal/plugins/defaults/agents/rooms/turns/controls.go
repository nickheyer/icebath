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

// What starts the name the preparation of a stalled room is tried again by, before the newest seq of its log as it was shown
const preparation = "prepare:"

// A refusal of the runtime in words of its own, which errors.Is tells as the refusal of the rooms it is a kind of
type refusal struct {
	kind *room.Refusal
	text string
}

func (r *refusal) Error() string { return r.text }

// Whether the target is the refusal of the rooms this one is a kind of, or what that is a kind of
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

// A refusal of the kind in the words given
func refuse(kind *room.Refusal, format string, args ...any) error {
	return &refusal{kind: kind, text: fmt.Sprintf(format, args...)}
}

// Stops the work of the room under the id of the stop: the stop is written to the log, which ends every discussion started before
// it. Every reply that waits or was put off is cancelled, the run of one put off asked to stop wherever it may still go on. And every one
// that runs or was lost is noted as being stopped and its run asked to stop wherever it goes on, the worker of the room cancelling it
// once the run ended. The event of the stop, how many replies it reached, and whether the stop was written under that id before. Safe
// from an icebath that does not run the replies of the room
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

// Stops one reply under the id of the stop as it stands, read again when it changed first, a few times. false for one that was over
// before the stop reached it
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
			// A try put off while its run could not be looked at or did not stop may still go on where it ran, so that run is asked to
			// stop as the try is cancelled
			if _, err = r.store.Cancel(ctx, identity, cancel, task.Cancels); err == nil {
				r.interrupt(found, task, stopWhy)
			}
		case room.Running, room.Indeterminate:
			if _, err = r.store.BeginStop(ctx, identity, cancel, task.Cancels); err == nil {
				r.interrupt(found, task, stopWhy)
			}
		case room.Stopping:
			// A stop asked before is the one the reply is stopped under, and its run is asked again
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

// Asks the run of the try the task is at to stop, saying why, wherever it goes on: at once in this icebath, within a few seconds in
// another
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

// The task of the id in the room, however it stands. ErrNoTask when the room has none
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

// The tries and the stops a change of the task is fenced on: those given, those the task stands at when none is given
func fence(task room.Task, generation, cancels int64) (int64, int64) {
	if generation == 0 && cancels == 0 {
		return task.Generation, task.Cancels
	}
	return generation, cancels
}

// Has a reply that was put off tried again, back in the queue, fenced on the try and the stops given, as it stands for 0 and 0; or,
// for prepare: and a seq, has the preparation of a stalled room tried again now, the room stalled at once when it fails again, and
// gives no task. Safe from an icebath that does not run the replies of the room
func (r *Runtime) Retry(ctx context.Context, binding room.Binding, task string, generation, cancels int64) (*room.Task, error) {
	if seq, named := strings.CutPrefix(task, preparation); named {
		if _, err := strconv.ParseUint(seq, 10, 63); err != nil {
			return nil, refuse(room.ErrInvalid, "%s is not a room preparation. Retry it as prepare: followed by the latest event in "+
				"the log, such as prepare:12.", task)
		}
		stall, err := r.store.Stalled(ctx, binding.Room)
		if err != nil {
			return nil, err
		}
		if !stall.Stalled {
			return nil, refuse(room.ErrTransition, "The room is not stalled, so there is nothing to try again.")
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
		return nil, refuse(room.ErrTransition, "It is not known yet whether that reply ended, so it can't be tried again. Wait for it "+
			"to be found, or discard it.")
	case current.Status != room.Deferred:
		return nil, refuse(room.ErrTransition, "That reply is %s, so there is nothing to try again.", current.Status)
	case current.Generation > 0 && r.live(member.Profile, room.Origin(current.Identity, current.Generation)):
		return nil, refuse(room.ErrTransition, "The member is still on its deferred try. Stop the room's work, or wait "+
			"for it to end, then try again.")
	}
	generation, cancels = fence(current, generation, cancels)
	retried, err := r.store.RequeueDeferred(ctx, current.Identity, binding, generation, cancels)
	if err != nil {
		return nil, err
	}
	return &retried, nil
}

// Lets go of a reply so the discussion goes on without it: one that was put off or lost is cancelled, its run asked to stop wherever it
// may still go on. Fenced on the try and the stops given, as the reply stands for 0 and 0; the reply
// as it stands after, which letting it go again gives too. Safe from an icebath that does not run the replies of the room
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
	// The stop a reply is let go under names its try, so letting the same try go again finds it gone under the same stop
	cancel := "discard:" + strconv.FormatInt(current.Generation, 10)
	var discarded room.Task
	switch current.Status {
	case room.Deferred:
		// A try put off while its run could not be looked at or did not stop may still go on where it ran, so that run is asked to stop
		r.interrupt(found, current, goneWhy)
		discarded, err = r.store.Cancel(ctx, current.Identity, cancel, cancels)
	case room.Indeterminate:
		r.interrupt(found, current, goneWhy)
		discarded, err = r.store.ResolveCancel(ctx, current.Identity, binding, generation, cancels, cancel)
	case room.Cancelled:
		if current.Cancel != cancel {
			return room.Task{}, refuse(room.ErrTransition, "That reply was already stopped, so there is nothing to discard.")
		}
		return current, nil
	default:
		return room.Task{}, refuse(room.ErrTransition, "That reply is %s, so it can't be discarded. Stop the room's work to stop it.",
			current.Status)
	}
	if err != nil {
		return room.Task{}, err
	}
	if err := files.Clear(r.config, current); err != nil {
		log.Warn().Str("room", found.ID).Str("task", current.Task).Err(err).Msg("A discarded reply's input files were not cleaned up")
	}
	return discarded, nil
}
