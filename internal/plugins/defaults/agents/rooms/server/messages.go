package server

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// continueTries is the maximum retry count when the room log advances during Continue.
const continueTries = 3

// posting returns the room actor for a user message: either the /room chat sender keyed by room.ChatID, or the local user under name.
func posting(ctx context.Context, from From, name string) room.Actor {
	if by := tools.AuthorOf(ctx); by != (tools.Author{}) {
		return room.Actor{Kind: room.ActorUser, ID: room.ChatID(by.ID), Name: strs.Head(strs.Filled(by.Name, by.ID), room.MaxName),
			Profile: from.Profile}
	}
	return room.Actor{Kind: room.ActorUser, ID: "local", Name: name, Profile: from.Profile}
}

// signed attaches the /room chat sender to draft's Message payload so triggered member replies run with their permissions,
// or leaves draft unchanged for the local user.
func signed(ctx context.Context, draft room.Draft) room.Draft {
	by := tools.AuthorOf(ctx)
	if said, ok := draft.Payload.(room.Message); ok && by != (tools.Author{}) {
		said.By, _ = tools.CleanAuthor(by.ID, by.Name, by.Bot, 0, "")
		draft.Payload = said
	}
	return draft
}

// Send posts a user message to the room, starting or continuing a discussion on the target thread (defaults to main).
// Returns the written event and whether it was replayed by client ID; preparation failures are logged and retried in the background.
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
	sender := posting(ctx, from, cmp.Or(strings.TrimSpace(name), from.Profile))
	draft, err := policy.Say(found, client, sender, thread, text, files)
	if err != nil {
		return room.Event{}, false, ruled(err)
	}
	event, replayed, err := v.post(ctx, found, signed(ctx, draft), files)
	if err != nil {
		return room.Event{}, false, err
	}
	v.prepare(ctx, found.Binding(), "a message")
	return event, replayed, nil
}

// post appends a user message after committing its attached files, releasing those files on failure.
// If the event ID already exists, it replays the append without modifying files.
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
			Msg("Failed to release files for unappended message; they will expire automatically")
	}
	return room.Event{}, false, err
}

// prepare clears any room stall after user action and triggers background preparation.
func (v *Verbs) prepare(ctx context.Context, binding room.Binding, after string) {
	if err := v.store.Unstall(ctx, binding.Room); err != nil {
		log.Warn().Str("room", binding.Room).Err(err).Msg("Failed to clear room stall after " + after)
	}
	if err := v.runtime.Prepare(ctx, binding, false); err != nil {
		log.Warn().Str("room", binding.Room).Err(err).
			Msg("Failed to prepare room after " + after + "; replies will be scheduled on the next pass")
	}
	v.runtime.Wake()
}

// Continue extends a paused discussion (the named one, or the most recently paused) by another round/reply allowance.
// Retries up to continueTries if the room log changes concurrently.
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
		v.prepare(ctx, found.Binding(), "a discussion was continued")
		return event, nil
	}
	return room.Event{}, refuse(room.ErrChanged, "The room changed while the discussion was continuing. Run /rooms continue %s again.",
		found.ID)
}
