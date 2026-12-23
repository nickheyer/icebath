package server

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Stop halts active and queued replies and ends active discussions in the room under cancel (generated if empty).
// Returns the stop event, count of affected replies, and whether cancel was already used; replica stops are queued for the host.
func (v *Verbs) Stop(ctx context.Context, from From, id, cancel string) (room.Event, int, bool, error) {
	if cancel = strings.TrimSpace(cancel); cancel == "" {
		cancel = "stop:" + strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Event{}, 0, false, err
	} else if ok {
		if _, err := v.queueOnce(ctx, copied, room.OpStop, cancel, queuedChange{Cancel: cancel}); err != nil {
			return room.Event{}, 0, false, err
		}
		return room.Event{Room: copied.Room.ID, Payload: room.Halt{Cancel: cancel}}, 0, false, nil
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Event{}, 0, false, err
	}
	event, stopped, replayed, err := v.runtime.Halt(ctx, found.Binding(), cancel)
	if err != nil {
		return room.Event{}, 0, false, err
	}
	v.runtime.Wake()
	return event, stopped, replayed, nil
}

// Retry requeues a deferred reply or retries stalled room preparation (when task is "prepare:<seq>"), fenced on generation and cancels (0, 0 uses current values).
// Returns the updated task, or nil for preparation retries and queued replica operations.
func (v *Verbs) Retry(ctx context.Context, from From, id, task string, generation, cancels int64) (*room.Task, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return nil, err
	} else if ok {
		_, err := v.queue(ctx, copied, room.OpRetry, queuedChange{Task: strings.TrimSpace(task), Generation: generation, Cancels: cancels})
		return nil, err
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return nil, err
	}
	retried, err := v.runtime.Retry(ctx, found.Binding(), strings.TrimSpace(task), generation, cancels)
	if err != nil {
		return nil, err
	}
	v.runtime.Wake()
	return retried, nil
}

// Discard cancels a deferred or indeterminate reply so the discussion can continue without it, fenced on generation and cancels (0, 0 uses current values).
// For replicas, queues the discard for the host and returns the requested task.
func (v *Verbs) Discard(ctx context.Context, from From, id, task string, generation, cancels int64) (room.Task, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Task{}, err
	} else if ok {
		task = strings.TrimSpace(task)
		if _, err := v.queue(ctx, copied, room.OpDiscard, queuedChange{Task: task, Generation: generation, Cancels: cancels}); err != nil {
			return room.Task{}, err
		}
		return room.Task{Identity: room.Identity{Room: copied.Room.ID, Task: task}, Generation: generation, Cancels: cancels}, nil
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Task{}, err
	}
	discarded, err := v.runtime.Discard(ctx, found.Binding(), strings.TrimSpace(task), generation, cancels)
	if err != nil {
		return room.Task{}, err
	}
	v.runtime.Wake()
	return discarded, nil
}

// Approve records the user's choice for a pending member approval prompt matching the task, generation, and request ID.
// For replicas, queues the approval for the host.
func (v *Verbs) Approve(ctx context.Context, from From, id, member, task string, generation int64, request,
	choice string) (room.Ask, error) {
	choice = strings.TrimSpace(choice)
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Ask{}, err
	} else if ok {
		if _, err := v.queue(ctx, copied, room.OpApprove, queuedChange{Member: member, Task: task, Generation: generation, Request: request,
			Choice: choice}); err != nil {
			return room.Ask{}, err
		}
		return room.Ask{Room: copied.Room.ID, Member: member, Task: task, Generation: generation, Request: request, Choice: choice}, nil
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Ask{}, err
	}
	ask, err := v.store.Answer(ctx, found.ID, member, task, generation, request, choice)
	if err != nil {
		return room.Ask{}, err
	}
	v.runtime.Wake()
	return ask, nil
}
