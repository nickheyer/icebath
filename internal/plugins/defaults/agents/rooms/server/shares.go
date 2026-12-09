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

// Peers returns the peers in the profile for sharing rooms and seating members, the shares for the room when the id is not empty, and
// the public address where other icebaths reach this icebath. room.ErrOwner refuses a room the caller does not own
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
		if err := v.admits(ctx, found); err != nil {
			return nil, nil, "", err
		}
		if shares, err = v.store.Shares(ctx, found.ID); err != nil {
			return nil, nil, "", err
		}
	}
	return listed, shares, strings.TrimSpace(cfg.GetString(serverconfig.PublicURL)), nil
}

// Share shares the room this icebath hosts with the named peer in the profile. From the next sync, the peer keeps a copy of the room for
// its users to read and use. Share returns the existing share when the room is shared with that peer already, and refuses a copy because
// only the room host shares a room
func (v *Verbs) Share(ctx context.Context, from From, id, peer string) (room.Share, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Share{}, err
	} else if ok {
		return room.Share{}, refuse(room.ErrReplica, "Only %s, the room's host, can share it.", copied.Label)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Share{}, err
	}
	if v.peers == nil {
		return room.Share{}, refuse(room.ErrInvalid, "This icebath has no peer support, so the room can't be shared.")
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

// Unshare stops sharing the room with the named peer in the profile, and the peer drops its copy at the next sync. room.ErrOwner refuses
// a room the caller does not own
func (v *Verbs) Unshare(ctx context.Context, from From, id, peer string) (room.Share, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Share{}, err
	} else if ok {
		return room.Share{}, refuse(room.ErrReplica, "Only %s, the room's host, can share it.", copied.Label)
	}
	found, err := v.store.Room(ctx, id, true)
	if err != nil {
		return room.Share{}, err
	}
	if err := v.admits(ctx, found); err != nil {
		return room.Share{}, err
	}
	share, err := v.store.Unshare(ctx, found.ID, from.Profile, strings.ToLower(strings.TrimSpace(peer)))
	if err != nil {
		return room.Share{}, err
	}
	v.pump.Wake()
	return share, nil
}

// ReplicaState returns the local copy for a room that another icebath hosts, with the work state that the copy home reported last, and
// the changes queued on the copy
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

// Promoted is the result of Promote: the room this icebath now hosts, the previous host, the count of applied changes that were queued
// on the copy, and the changes that failed
type Promoted struct {
	Room     room.Room
	Previous string
	Applied  int
	Failed   []string
}

// Promote continues the local copy as a room this icebath hosts, at the epoch after the home epoch, for the given reason. The room keeps
// the copied log and the caller owns it, unless an owner of the id was kept here before. A member with a profile on this computer gets
// seated as a local member, and every other member is reached through the peers here. Promote then replays the changes queued on the
// copy as the local user. The home gives the room up when it learns about the promotion at its next sync
func (v *Verbs) Promote(ctx context.Context, from From, id, reason string) (Promoted, error) {
	subject, _, err := v.actor()
	if err != nil {
		return Promoted{}, err
	}
	copied, ok, err := v.copyOf(ctx, id, false)
	if err != nil {
		return Promoted{}, err
	}
	if !ok {
		return Promoted{}, refuse(room.ErrNoRoom, "No room another icebath shares with this one has the id %s.", strings.TrimSpace(id))
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = copied.Label + ", the room's host, is gone."
	}
	// The changes queued for the home and their message files are read before the copy goes away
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
	promoted, err := v.store.Promote(ctx, copied.Room.ID, reason, subject)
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
		log.Warn().Str("room", promoted.ID).Err(err).Msg("The queued changes on a promoted room copy could not be cleared")
	}
	v.runtime.Wake()
	return out, nil
}

// replay applies one change queued on the copy as the local user, after this icebath took the room over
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
		// Approvals, retries and discards target replies at the home. Those replies start again here, so these changes do nothing
	case room.OpDisband:
		_, _, err = v.Disband(ctx, from, found.ID)
	}
	return err
}

// Work returns the room hosts from the start, and the work record from each host, the current host first. For a copy, it returns the
// copy host and the work record that the copy home sent last. room.ErrOwner refuses a room the caller does not own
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
	if err := v.admits(ctx, found); err != nil {
		return nil, nil, err
	}
	spans, err := v.store.History(ctx, found.ID)
	if err != nil {
		return nil, nil, err
	}
	records, err := v.store.Records(ctx, found.ID)
	return spans, records, err
}
