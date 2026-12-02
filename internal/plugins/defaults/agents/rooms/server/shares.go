package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

// The peers of the profile a room may be shared with or seat members of, the peers the room of the id is shared with when one is named,
// and the address other icebaths reach this one at
func (v *Verbs) Peers(ctx context.Context, from From, id string) ([]peers.Peer, []room.Share, string, error) {
	cfg := v.config.In(from.Profile)
	var listed []peers.Peer
	if v.peers != nil {
		var err error
		if listed, err = v.peers.List(cfg); err != nil {
			return nil, nil, "", err
		}
	}
	var shares []room.Share
	if id = strings.TrimSpace(id); id != "" {
		found, err := v.store.Room(ctx, id, true)
		if err != nil {
			return nil, nil, "", err
		}
		if shares, err = v.store.Shares(ctx, found.ID); err != nil {
			return nil, nil, "", err
		}
	}
	return listed, shares, strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)), nil
}

// Shares the room this icebath hosts with the peer of the profile, which keeps a copy its people read and act on from the next sync; the
// share there already when it is. Refused for a copy, which only its home shares
func (v *Verbs) Share(ctx context.Context, from From, id, peer string) (room.Share, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Share{}, err
	} else if ok {
		return room.Share{}, refuse(room.ErrReplica, "Only %s, the home of the room, shares it.", copied.Label)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Share{}, err
	}
	if v.peers == nil {
		return room.Share{}, refuse(room.ErrInvalid, "This icebath reaches no peers, so the room can't be shared.")
	}
	target, err := v.peers.Target(v.config.In(from.Profile), strings.TrimSpace(peer))
	if err != nil {
		return room.Share{}, ruled(err)
	}
	share, err := v.store.Share(ctx, found.Binding(), from.Profile, target.Peer.Name)
	if err != nil {
		return room.Share{}, err
	}
	log.Info().Str("room", found.ID).Str("peer", target.Peer.Name).Str("profile", from.Profile).Msg("A room was shared with a peer")
	v.pump.Wake()
	return share, nil
}

// Stops sharing the room with the peer of the profile, which drops its copy at the next sync
func (v *Verbs) Unshare(ctx context.Context, from From, id, peer string) (room.Share, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Share{}, err
	} else if ok {
		return room.Share{}, refuse(room.ErrReplica, "Only %s, the home of the room, shares it.", copied.Label)
	}
	found, err := v.store.Room(ctx, id, true)
	if err != nil {
		return room.Share{}, err
	}
	share, err := v.store.Unshare(ctx, found.ID, from.Profile, strings.ToLower(strings.TrimSpace(peer)))
	if err != nil {
		return room.Share{}, err
	}
	v.pump.Wake()
	return share, nil
}

// The copy kept here of the room another icebath hosts, how its work stands as its home last told it, and the changes queued on it
func (v *Verbs) ReplicaState(ctx context.Context, from From, id string) (State, []room.Op, error) {
	copied, ok, err := v.copyOf(ctx, id, true)
	if err != nil {
		return State{}, nil, err
	}
	if !ok {
		return State{}, nil, refuse(room.ErrNoRoom, "No room another icebath shares with this one has the id %s.", strings.TrimSpace(id))
	}
	state, err := v.replicaState(ctx, copied, true)
	if err != nil {
		return State{}, nil, err
	}
	ops, err := v.store.Outbox(ctx, copied.Room.ID)
	return state, ops, err
}

// What Promote did: the room as it is hosted here now, the icebath that hosted it, and the changes queued on the copy made here as it
// was continued, with those that failed
type Promoted struct {
	Room     room.Room
	Previous string
	Applied  int
	Failed   []string
}

// Continues the copy kept here as a room this icebath hosts, at the epoch after the one its home hosted it at, for the reason given: its
// log as kept, members of this computer seated as such and the others reached through the peers here, and the changes queued on the copy
// made here as the person here. The home gives the room up as soon as it learns of it, at the next sync it makes
func (v *Verbs) Promote(ctx context.Context, from From, id, reason string) (Promoted, error) {
	copied, ok, err := v.copyOf(ctx, id, false)
	if err != nil {
		return Promoted{}, err
	}
	if !ok {
		return Promoted{}, refuse(room.ErrNoRoom, "No room another icebath shares with this one has the id %s.", strings.TrimSpace(id))
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = copied.Label + ", the home of the room, is gone."
	}
	// What was queued for the home, with the files of its messages, is read before the copy goes
	ops, err := v.store.Outbox(ctx, copied.Room.ID)
	if err != nil {
		return Promoted{}, err
	}
	type carried struct {
		op      room.Op
		uploads []room.Uploaded
	}
	var queued []carried
	for _, op := range ops {
		if op.Acked || op.Op == room.OpFetch {
			continue
		}
		held := carried{op: op}
		if op.Op == room.OpSend {
			var said queuedSend
			if json.Unmarshal(op.Params, &said) == nil && len(said.Files) > 0 {
				ids := make([]string, len(said.Files))
				for i, file := range said.Files {
					ids[i] = file.ID
				}
				if held.uploads, err = v.store.Uploads(ctx, copied.Room.ID, ids); err != nil {
					return Promoted{}, err
				}
			}
		}
		queued = append(queued, held)
	}
	promoted, err := v.store.Promote(ctx, copied.Room.ID, reason)
	if err != nil {
		return Promoted{}, err
	}
	log.Info().Str("room", promoted.ID).Str("previous", copied.Room.Authority).Int64("epoch", promoted.Epoch).
		Msg("A room shared with this icebath was continued here")
	out := Promoted{Room: promoted, Previous: copied.Room.Authority}
	for _, held := range queued {
		if err := v.replay(ctx, from, promoted, held.op, held.uploads); err != nil {
			out.Failed = append(out.Failed, held.op.Op+": "+worded(err))
			continue
		}
		out.Applied++
	}
	if err := v.store.ClearOutbox(ctx, promoted.ID); err != nil {
		log.Warn().Str("room", promoted.ID).Err(err).Msg("The changes queued on a copy that was continued here could not be let go")
	}
	v.runtime.Wake()
	return out, nil
}

// Makes a change queued on a copy, once the room is hosted here, as the person here
func (v *Verbs) replay(ctx context.Context, from From, found room.Room, op room.Op, uploads []room.Uploaded) error {
	if op.Op == room.OpSend {
		var said queuedSend
		if err := json.Unmarshal(op.Params, &said); err != nil {
			return err
		}
		files := make([]room.File, 0, len(uploads))
		for _, upload := range uploads {
			kept, err := v.store.Put(ctx, room.Upload{Room: found.ID, ID: upload.Upload, Name: upload.Name, Mime: upload.Mime, Data: upload.Data})
			if err != nil {
				return err
			}
			files = append(files, kept)
		}
		_, _, err := v.Send(ctx, from, found.ID, said.Client, said.Thread, said.Name, said.Text, files)
		return err
	}
	var change queuedChange
	if err := json.Unmarshal(op.Params, &change); err != nil {
		return err
	}
	var err error
	switch op.Op {
	case room.OpRename:
		_, _, _, err = v.Rename(ctx, from, found.ID, change.Name, change.Event)
	case room.OpStop:
		_, _, _, err = v.Stop(ctx, from, found.ID, change.Cancel)
	case room.OpContinue:
		_, err = v.Continue(ctx, from, found.ID, change.Discussion)
	case room.OpApprove, room.OpRetry, room.OpDiscard:
		// What a reply of the home waited on is not this icebath's: the replies start afresh here
	case room.OpDisband:
		_, _, err = v.Disband(ctx, from, found.ID)
	}
	return err
}

// Who hosted the room from its start, and what each host was doing in it as it last told, the host now first. Of a copy, what its home
// told
func (v *Verbs) Work(ctx context.Context, from From, id string) ([]room.Span, []room.Evidence, error) {
	if copied, ok, err := v.copyOf(ctx, id, true); err != nil {
		return nil, nil, err
	} else if ok {
		var records []room.Evidence
		if copied.Work != nil {
			records = append(records, *copied.Work)
		}
		return []room.Span{{Authority: copied.Room.Authority, Epoch: copied.Room.Epoch}}, records, nil
	}
	found, err := v.store.Room(ctx, id, true)
	if err != nil {
		return nil, nil, err
	}
	spans, err := v.store.History(ctx, found.ID)
	if err != nil {
		return nil, nil, err
	}
	records, err := v.store.Records(ctx, found.ID)
	return spans, records, err
}
