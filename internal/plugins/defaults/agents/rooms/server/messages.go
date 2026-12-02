package server

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Times Continue reads how the discussion stands again when the log moved on before its event was written
const continueTries = 3

// Posts a message of the person to the room, which starts a discussion among its members: under the id the sender gives it, one made
// for it when empty, on the thread named, the main one when empty, called by the name given, the profile it was sent from when empty,
// with the files uploaded for it. The event as it was written before and true when it was sent under that id already. The message is
// kept whether or not the room could be prepared at once: what failed there is told in the log, and the runtime tries again
func (v *Verbs) Send(ctx context.Context, from From, id, client, thread, name, text string, files []room.File) (room.Event, bool, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Event{}, false, err
	} else if ok {
		return v.sendCopy(ctx, from, copied, client, thread, name, text, files)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Event{}, false, err
	}
	if client = strings.TrimSpace(client); client == "" {
		client = strs.Random(16)
	}
	sender := room.Actor{Kind: room.ActorUser, ID: "local", Name: cmp.Or(strings.TrimSpace(name), from.Profile), Profile: from.Profile}
	draft, err := policy.Say(found, client, sender, thread, text, files)
	if err != nil {
		return room.Event{}, false, ruled(err)
	}
	event, replayed, err := v.post(ctx, found, draft, files)
	if err != nil {
		return room.Event{}, false, err
	}
	v.prepare(ctx, found.Binding(), "a message")
	return event, replayed, nil
}

// Appends the message of the person with its files committed to it first, and lets them go again when it could not be written. A
// message of that id that is in the log already is told again as it is, its files left alone
func (v *Verbs) post(ctx context.Context, found room.Room, draft room.Draft, files []room.File) (room.Event, bool, error) {
	if len(files) == 0 {
		return v.store.Append(ctx, draft)
	}
	_, sent, err := v.store.Event(ctx, found.ID, draft.ID, false)
	if err != nil {
		return room.Event{}, false, err
	}
	if sent {
		return v.store.Append(ctx, draft)
	}
	ids := make([]string, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	if _, err := v.store.Commit(ctx, room.Commit{Room: found.ID, Event: draft.ID, Files: ids, Shown: true}); err != nil {
		return room.Event{}, false, err
	}
	event, replayed, err := v.store.Append(ctx, draft)
	if err == nil {
		return event, replayed, nil
	}
	if _, aborted := v.store.Abort(ctx, found.ID, draft.ID, ids); aborted != nil {
		log.Warn().Str("room", found.ID).Str("event", draft.ID).Err(aborted).
			Msg("The files of a message that was not written could not be let go, so they stay held until their time is over")
	}
	return room.Event{}, false, err
}

// Has the room prepared now that the person moved it on, its stall forgotten: its next reply admitted, or its discussion told at rest.
// What fails here fails after what the person did is in the log, so it is told in the log and the runtime tries again
func (v *Verbs) prepare(ctx context.Context, binding room.Binding, after string) {
	if err := v.store.Unstall(ctx, binding.Room); err != nil {
		log.Warn().Str("room", binding.Room).Err(err).Msg("The stall of the room could not be forgotten after " + after)
	}
	if err := v.runtime.Prepare(ctx, binding, false); err != nil {
		log.Warn().Str("room", binding.Room).Err(err).
			Msg("The room could not be prepared after " + after + ", so its members are given their replies as the rooms are looked at")
	}
	v.runtime.Wake()
}

// Lets the discussion that paused at the most rounds or replies it may take go on for as many again: the one named, the one that came to
// rest last when none is. The event is fenced on the log as it was read, and read again when the log moved on first
func (v *Verbs) Continue(ctx context.Context, from From, id, discussion string) (room.Event, error) {
	discussion = strings.TrimSpace(discussion)
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Event{}, err
	} else if ok {
		if _, err := v.queue(ctx, copied, room.OpContinue, queuedChange{Discussion: discussion}); err != nil {
			return room.Event{}, err
		}
		return room.Event{Room: copied.Room.ID, Payload: room.Continuation{Discussion: discussion}}, nil
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Event{}, err
	}
	for range continueTries {
		pause, err := v.store.Pause(ctx, found.ID, discussion)
		if err != nil {
			return room.Event{}, err
		}
		draft, err := policy.Continue(found, pause)
		if err != nil {
			return room.Event{}, ruled(err)
		}
		event, _, err := v.store.Append(ctx, draft)
		if errors.Is(err, room.ErrChanged) {
			continue
		}
		if err != nil {
			return room.Event{}, err
		}
		v.prepare(ctx, found.Binding(), "a discussion was let go on")
		return event, nil
	}
	return room.Event{}, refuse(room.ErrChanged, "The room kept changing. Try Continue again.")
}
