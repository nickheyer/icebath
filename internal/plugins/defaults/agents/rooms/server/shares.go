package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Peers returns configured peers for the profile, active shares for room id (if non-empty), and the local public URL.
// Returns room.ErrOwner if the caller does not own the room.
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

// Share shares a locally hosted room with the named peer; returns the existing share if already shared.
func (v *Verbs) Share(ctx context.Context, from From, id, peer string) (room.Share, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Share{}, err
	} else if ok {
		return room.Share{}, refuse(room.ErrReplica, "Only host %s can share this room.", copied.Label)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.Share{}, err
	}
	if v.peers == nil {
		return room.Share{}, refuse(room.ErrInvalid, "Peer support is disabled, so the room cannot be shared.")
	}
	target, err := v.peers.Target(v.config.In(from.Profile), strings.TrimSpace(peer))
	if err != nil {
		return room.Share{}, ruled(err)
	}
	share, err := v.store.Share(ctx, found.Binding(), from.Profile, target.Peer.Name)
	if err != nil {
		return room.Share{}, err
	}
	log.Info().Str("room", found.ID).Str("peer", target.Peer.Name).Str("profile", from.Profile).Msg("Shared room with peer")
	v.pump.Wake()
	return share, nil
}

// Unshare stops sharing a room with the named peer; the peer drops its replica on the next sync.
// Returns room.ErrOwner if the caller does not own the room.
func (v *Verbs) Unshare(ctx context.Context, from From, id, peer string) (room.Share, error) {
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.Share{}, err
	} else if ok {
		return room.Share{}, refuse(room.ErrReplica, "Only host %s can share this room.", copied.Label)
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

// ReplicaState returns the state and queued outbox operations for a local room replica.
func (v *Verbs) ReplicaState(ctx context.Context, from From, id string) (State, []room.Op, error) {
	copied, ok, err := v.copyOf(ctx, id, true)
	if err != nil {
		return State{}, nil, err
	}
	if !ok {
		return State{}, nil, refuse(room.ErrNoRoom, "No shared replica found for room ID %s.", strings.TrimSpace(id))
	}
	state, err := v.replicaState(ctx, copied, true)
	if err != nil {
		return State{}, nil, err
	}
	ops, err := v.store.Outbox(ctx, copied.Room.ID)
	return state, ops, err
}

// Promoted summarizes the result of taking over hosting a replica locally.
type Promoted struct {
	Room     room.Room
	Previous string
	Applied  int
	Failed   []string
}

// Promote takes over hosting a local replica at epoch+1, claiming ownership and replaying queued outbox operations locally.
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
		return Promoted{}, refuse(room.ErrNoRoom, "No shared replica found for room ID %s.", strings.TrimSpace(id))
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "Host " + copied.Label + " is unavailable."
	}
	// Read queued operations and message uploads before promotion removes the replica.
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
		Msg("Promoted shared replica to local host")
	out := Promoted{Room: promoted, Previous: copied.Room.Authority}
	for _, held := range queued {
		if err := v.replay(ctx, from, promoted, held.op, held.uploads); err != nil {
			out.Failed = append(out.Failed, held.op.Op+": "+worded(err))
			continue
		}
		out.Applied++
	}
	if err := v.store.ClearOutbox(ctx, promoted.ID); err != nil {
		log.Warn().Str("room", promoted.ID).Err(err).Msg("Failed to clear outbox after promoting replica")
	}
	v.runtime.Wake()
	return out, nil
}

// replay applies one queued outbox operation locally after replica promotion.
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
		// The message keeps the chat sender who queued it on the replica.
		_, _, err := v.Send(tools.WithAuthor(ctx, said.By), from, found.ID, said.Client, said.Thread, said.Name, said.Text, files)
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
		// Approvals, retries, and discards targeted tasks on the previous host and do not apply to restarted tasks here.
	case room.OpDisband:
		_, _, err = v.Disband(ctx, from, found.ID)
	case room.OpConfigure:
		_, _, _, err = v.Configure(ctx, from, found.ID, change.Event, change.Purpose, change.Notes, change.Routing, change.Lead)
	case room.OpMembers:
		// Promotion and earlier replayed changes advanced the room revision, so the change applies to the roster as it stands now.
		current, read := v.store.Room(ctx, found.ID, false)
		if read != nil {
			return read
		}
		_, _, err = v.EditMembers(ctx, from, found.ID, change.Event, current.Revision, change.Members)
	}
	return err
}

// Work returns the hosting lineage and work evidence records for a room or replica.
// Returns room.ErrOwner if the caller does not own a local room.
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
