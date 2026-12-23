package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// copyOf returns the local replica for id if it is not hosted locally, or false otherwise.
func (v *Verbs) copyOf(ctx context.Context, id string, disbanded bool) (room.Replica, bool, error) {
	id = strings.TrimSpace(id)
	if _, err := v.store.Room(ctx, id, true); err == nil || !errors.Is(err, room.ErrNoRoom) || errors.Is(err, room.ErrExpired) {
		return room.Replica{}, false, nil
	}
	copied, err := v.store.Replica(ctx, id, disbanded)
	switch {
	case errors.Is(err, room.ErrNoRoom):
		return room.Replica{}, false, nil
	case err != nil:
		return room.Replica{}, false, err
	}
	if err := reachable(ctx, copied); err != nil {
		return room.Replica{}, false, err
	}
	return copied, true, nil
}

// reachable returns room.ErrOwner when the request's connection cannot act for the profile a replica is shared with. A ticket for one
// profile reaches only the replicas shared with that profile.
func reachable(ctx context.Context, copied room.Replica) error {
	if server.Reaches(ctx, copied.Profile) {
		return nil
	}
	return refuse(room.ErrOwner, "%s is shared with profile %s, which this connection cannot act for.", copied.Room.Name, copied.Profile)
}

// own returns the locally owned room for id, returning room.ErrOwner if unowned or room.ErrAuthority if hosted elsewhere.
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
		return room.Room{}, refuse(room.ErrAuthority, "%s is hosted by another icebath instance since epoch %d and must be modified there.",
			found.Name, found.Epoch)
	}
	return found, nil
}

// replicaState builds a State for a local replica from its last reported host status and queued outbox count.
func (v *Verbs) replicaState(ctx context.Context, copied room.Replica, whole bool) (State, error) {
	state := State{Room: copied.Room, Replica: &copied}
	if copied.Status != "" {
		var told Told
		if err := json.Unmarshal([]byte(copied.Status), &told); err != nil {
			log.Warn().Str("room", copied.Room.ID).Err(err).Msg("Failed to decode shared room status from host")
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

// queue appends an operation to the replica outbox and wakes the sync pump; fails if the replica is disbanded.
func (v *Verbs) queue(ctx context.Context, copied room.Replica, op string, params any) (string, error) {
	if !copied.Room.Live() {
		return "", refuse(room.ErrNoRoom, "%s was disbanded by its host and cannot be modified.", copied.Room.Name)
	}
	id, err := v.store.Queue(ctx, copied.Room.ID, op, params)
	if err == nil {
		v.pump.Wake()
	}
	return id, err
}

// queueOnce queues op for the host of copied as queue does, unless an operation of the same kind carrying key still waits in the outbox
// for the host, whose ID it returns instead. key is the client-made ID the change carries (a message, rename, settings, roster or stop
// ID), so a request sent again after its answer was lost queues its change once. The host applies a change under its ID once either way.
func (v *Verbs) queueOnce(ctx context.Context, copied room.Replica, op, key string, params any) (string, error) {
	v.queueing.Lock()
	defer v.queueing.Unlock()
	ops, err := v.store.Outbox(ctx, copied.Room.ID)
	if err != nil {
		return "", err
	}
	for _, waiting := range ops {
		if waiting.Op == op && !waiting.Acked && keyOf(waiting) == key {
			return waiting.ID, nil
		}
	}
	return v.queue(ctx, copied, op, params)
}

// keyOf returns the client-made ID a queued operation carries: the message ID of a send, the stop ID of a stop, and the event ID of any
// other change.
func keyOf(op room.Op) string {
	if op.Op == room.OpSend {
		var said queuedSend
		if json.Unmarshal(op.Params, &said) != nil {
			return ""
		}
		return said.Client
	}
	var change queuedChange
	if json.Unmarshal(op.Params, &change) != nil {
		return ""
	}
	return cmp.Or(change.Event, change.Cancel)
}

// queuedSend is the outbox payload for a message queued on a replica.
type queuedSend struct {
	Client string      `json:"client"`
	Thread string      `json:"thread"`
	Text   string      `json:"text"`
	Name   string      `json:"name"`
	Files  []room.File `json:"files,omitempty"`
	// Chat user who posted the message via /room, or zero when posted locally.
	By tools.Author `json:"by,omitzero"`
}

// sendCopy validates a user message locally, verifies uploaded attachments, and queues it in the replica outbox.
func (v *Verbs) sendCopy(ctx context.Context, from From, copied room.Replica, client, thread, name, text string,
	files []room.File) (room.Event, bool, error) {
	if client = strings.TrimSpace(client); client == "" {
		client = strs.Random(16)
	}
	sender := posting(ctx, from, strs.Filled(strings.TrimSpace(name), from.Profile))
	draft, err := policy.Say(copied.Room, client, sender, thread, text, files)
	if err != nil {
		return room.Event{}, false, ruled(err)
	}
	draft = signed(ctx, draft)
	ids := make([]string, len(files))
	for i, file := range files {
		ids[i] = file.ID
	}
	if _, err := v.store.Uploads(ctx, copied.Room.ID, ids); err != nil {
		return room.Event{}, false, err
	}
	said, _ := draft.Payload.(room.Message)
	if _, err := v.queueOnce(ctx, copied, room.OpSend, client, queuedSend{Client: client, Thread: said.Thread, Text: said.Text,
		Name: sender.Name, Files: said.Files, By: tools.AuthorOf(ctx)}); err != nil {
		return room.Event{}, false, err
	}
	return room.Event{Room: copied.Room.ID, ID: draft.ID, Actor: sender, Epoch: copied.Room.Epoch, Payload: draft.Payload}, false, nil
}

// queuedChange is the outbox payload for non-message replica mutations.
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
	// Purpose, Notes, Routing, and Lead carry a settings change; nil Routing or Lead keeps the host's value.
	Purpose string  `json:"purpose,omitempty"`
	Notes   string  `json:"notes,omitempty"`
	Routing *string `json:"routing,omitempty"`
	Lead    *string `json:"lead,omitempty"`
	// Revision and Members carry a roster change against the room revision the replica showed.
	Revision int64         `json:"revision,omitempty"`
	Members  []room.Member `json:"members,omitempty"`
}

// answering returns the approval prompts the replica outbox already answers and the host has not refused, keyed by answerKey.
func (v *Verbs) answering(ctx context.Context, id string) (map[string]bool, error) {
	ops, err := v.store.Outbox(ctx, id)
	if err != nil {
		return nil, err
	}
	sent := map[string]bool{}
	for _, op := range ops {
		var change queuedChange
		if op.Op == room.OpApprove && op.Error == "" && json.Unmarshal(op.Params, &change) == nil {
			sent[answerKey(change.Member, change.Task, change.Request)] = true
		}
	}
	return sent, nil
}

// answerKey identifies one approval prompt by member, task, and request.
func answerKey(member, task, request string) string {
	return member + "\x00" + task + "\x00" + request
}

// downloadCopy returns a cached replica file if present, or queues a fetch request and asks the caller to retry.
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
	return room.File{}, nil, refuse(room.ErrNoFile, "Fetching file from host %s. Try again shortly.",
		copied.Label)
}
