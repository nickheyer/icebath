package server

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Stops the work of the room under the id of the stop, one made for it when empty: the reply that runs, those that wait, and every
// discussion started so far. The event of the stop, how many replies it reached, and true when it was asked under that id before. Of a
// copy, queued for its home, which reached none here
func (v *Verbs) Stop(ctx context.Context, from From, id, cancel string) (room.Event, int, bool, error) {
	if cancel = strings.TrimSpace(cancel); cancel == "" {
		cancel = "stop:" + strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Event{}, 0, false, err
	} else if ok {
		if _, err := v.queue(ctx, copied, room.OpStop, queuedChange{Cancel: cancel}); err != nil {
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

// Has a reply that was put off tried again, or the preparation of a room that stalled when the task is prepare: and a seq, fenced on the
// try and the stops it stood at as it was shown, as it stands for 0 and 0. The task as it stands after, nil for the preparation and for a
// copy, whose home takes the change once it is synced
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

// Lets go of a reply that was put off or whose outcome is not known, so the discussion goes on without it, fenced on the try and the stops
// it stood at as it was shown, as it stands for 0 and 0. Of a copy, queued for its home, the task given back as it was asked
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

// Answers the approval the reply of the member waits on with one of the choices it takes, as long as it is still the prompt of the try it
// was shown for. The approval as answered, which the icebath that runs the reply gives to its session. Of a copy, queued for its home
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
