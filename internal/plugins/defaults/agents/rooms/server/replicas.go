package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The copy kept here of the room of the id, false for a room this installation keeps as its own or keeps nothing of
func (v *Verbs) copyOf(ctx context.Context, id string, disbanded bool) (room.Replica, bool, error) {
	id = strings.TrimSpace(id)
	if _, err := v.store.Room(ctx, id, true); err == nil || !errors.Is(err, room.ErrNoRoom) || errors.Is(err, room.ErrExpired) {
		return room.Replica{}, false, nil
	}
	copied, err := v.store.Replica(ctx, id, disbanded)
	if errors.Is(err, room.ErrNoRoom) {
		return room.Replica{}, false, nil
	}
	return copied, err == nil, err
}

// The room of the id as this installation hosts it, for a change of it by its owner: room.ErrOwner for a room the caller does not own,
// and ErrAuthority, with who took it over, for one another icebath hosts by now
func (v *Verbs) own(ctx context.Context, id string, disbanded bool) (room.Room, error) {
	found, err := v.store.Room(ctx, id, disbanded)
	if err != nil {
		return room.Room{}, err
	}
	if err := v.admits(ctx, found); err != nil {
		return room.Room{}, err
	}
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return room.Room{}, err
	}
	if found.Authority != authority {
		return room.Room{}, refuse(room.ErrAuthority, "%s is hosted by another icebath since it took the room over at epoch %d, so it changes "+
			"there.", found.Name, found.Epoch)
	}
	return found, nil
}

// The copy as State gives a room: how its work stands as its home last told it, the whole of it when asked, and the changes queued on it
func (v *Verbs) replicaState(ctx context.Context, copied room.Replica, whole bool) (State, error) {
	state := State{Room: copied.Room, Replica: &copied}
	if copied.Status != "" {
		var told Told
		if err := json.Unmarshal([]byte(copied.Status), &told); err != nil {
			log.Warn().Str("room", copied.Room.ID).Err(err).Msg("A shared room's work status from its host could not be read")
		} else {
			state.Standing, state.Stall = told.Standing, told.Stall
			if whole {
				state.Tasks, state.Asks, state.Pause = told.Tasks, told.Asks, told.Pause
			}
		}
	}
	ops, err := v.store.Outbox(ctx, copied.Room.ID)
	if err != nil {
		return State{}, err
	}
	for _, op := range ops {
		if !op.Acked {
			state.Queued++
		}
	}
	return state, nil
}

// Queues a change of the copy for its home, refused for a copy of a room disbanded there. The id it is queued under
func (v *Verbs) queue(ctx context.Context, copied room.Replica, op string, params any) (string, error) {
	if !copied.Room.Live() {
		return "", refuse(room.ErrNoRoom, "%s was disbanded at its home, so nothing more is done in it.", copied.Room.Name)
	}
	id, err := v.store.Queue(ctx, copied.Room.ID, op, params)
	if err == nil {
		v.pump.Wake()
	}
	return id, err
}

// What a message queued on a copy carries: the event id it is sent under, its thread, text and files, and who sent it
type queuedSend struct {
	Client string      `json:"client"`
	Thread string      `json:"thread"`
	Text   string      `json:"text"`
	Name   string      `json:"name"`
	Files  []room.File `json:"files,omitempty"`
}

// Queues a message on the copy for its home: checked as the home checks it, its files uploaded to the copy first, the event it is
// written under there told back as it will be, its seq and time not known yet
func (v *Verbs) sendCopy(ctx context.Context, from From, copied room.Replica, client, thread, name, text string,
	files []room.File) (room.Event, bool, error) {
	if client = strings.TrimSpace(client); client == "" {
		client = strs.Random(16)
	}
	sender := room.Actor{Kind: room.ActorUser, ID: "local", Name: strs.Filled(strings.TrimSpace(name), from.Profile), Profile: from.Profile}
	draft, err := policy.Say(copied.Room, client, sender, thread, text, files)
	if err != nil {
		return room.Event{}, false, ruled(err)
	}
	ids := make([]string, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	if _, err := v.store.Uploads(ctx, copied.Room.ID, ids); err != nil {
		return room.Event{}, false, err
	}
	said, _ := draft.Payload.(room.Message)
	if _, err := v.queue(ctx, copied, room.OpSend, queuedSend{Client: client, Thread: said.Thread, Text: said.Text, Name: sender.Name,
		Files: said.Files}); err != nil {
		return room.Event{}, false, err
	}
	return room.Event{Room: copied.Room.ID, ID: draft.ID, Actor: sender, Epoch: copied.Room.Epoch, Payload: draft.Payload}, false, nil
}

// What a queued change of a copy names beside its kind
type queuedChange struct {
	Name       string `json:"name,omitempty"`
	Event      string `json:"event,omitempty"`
	Cancel     string `json:"cancel,omitempty"`
	Discussion string `json:"discussion,omitempty"`
	Task       string `json:"task,omitempty"`
	Generation int64  `json:"generation,omitempty"`
	Cancels    int64  `json:"cancels,omitempty"`
	Member     string `json:"member,omitempty"`
	Request    string `json:"request,omitempty"`
	Choice     string `json:"choice,omitempty"`
	File       string `json:"file,omitempty"`
}

// The bytes of a file of the copy as its home sent them. Otherwise a fetch of it queued for the home, and a refusal that says it comes
func (v *Verbs) downloadCopy(ctx context.Context, copied room.Replica, file string) (room.File, []byte, error) {
	found, data, ok, err := v.store.Fetched(ctx, copied.Room.ID, file)
	if err != nil {
		return room.File{}, nil, err
	}
	if ok {
		return found, data, nil
	}
	ops, err := v.store.Outbox(ctx, copied.Room.ID)
	if err != nil {
		return room.File{}, nil, err
	}
	asked := false
	for _, op := range ops {
		var change queuedChange
		if op.Op == room.OpFetch && !op.Acked && json.Unmarshal(op.Params, &change) == nil && change.File == file {
			asked = true
		}
	}
	if !asked {
		if _, err := v.store.Queue(ctx, copied.Room.ID, room.OpFetch, queuedChange{File: file}); err != nil {
			return room.File{}, nil, err
		}
		v.pump.Wake()
	}
	return room.File{}, nil, refuse(room.ErrNoFile, "The file is being fetched from %s, the room's host. Ask for it again in a moment.",
		copied.Label)
}
