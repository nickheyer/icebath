package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// seating tracks room members and remote peer invitations reserved before room creation.
type seating struct {
	members []room.Member
	seats   []invitee
}

// invitee stores a reserved remote member seat, its invitation response, and its grant scope.
type invitee struct {
	member  string
	seat    link.Seat
	invited link.Invited
	scope   string
}

// invite reserves seats on remote peers for remote members and verifies each peer is reachable at its advertised URL.
// If any member fails, previously reserved seats are released.
func (v *Verbs) invite(ctx context.Context, from From, spec room.Spec) (seating, error) {
	var out seating
	authority, err := v.store.Authority(ctx)
	if err != nil {
		return seating{}, err
	}
	cfg := v.config.In(from.Profile)
	for _, member := range spec.Members {
		if member.Peer == nil {
			out.members = append(out.members, member)
			continue
		}
		name := strings.TrimSpace(member.Peer.Name)
		wanted := name
		if there := strings.TrimSpace(member.Peer.Profile); there != "" {
			wanted += "/" + there
		}
		fail := func(err error) (seating, error) {
			return seating{}, besides(ruled(err), out.handBack(ctx, v.runtime, spec.ID))
		}
		if v.peers == nil {
			return fail(refuse(room.ErrInvalid, "Peer support is disabled, so %s cannot be seated.", wanted))
		}
		target, err := v.peers.Target(cfg, wanted)
		if err != nil {
			return fail(err)
		}
		id := cmp.Or(strings.TrimSpace(member.ID), target.Profile, target.Peer.Name)
		invited, err := link.Invite(ctx, target, link.Invitation{Room: spec.ID, Home: authority, Authority: authority, Epoch: 1, Member: id})
		if err != nil {
			return fail(refuse(room.ErrInvalid, "Peer %s rejected member %s: %s", target, id, worded(err)))
		}
		if invited.Catalog.URL == "" {
			// Without a public URL, grant revocations and seat requests cannot reach the peer.
			log.Info().Str("room", spec.ID).Str("member", id).Msg("Remote member has no public address; seat grant cannot be revoked or reached")
			return fail(refuse(room.ErrInvalid, "%s", invited.Catalog.Unreachable()))
		}
		seat := link.Seat{URL: invited.Catalog.URL, Grant: invited.Grant, Env: cfg.Getenv}
		scope := link.Claims{Room: spec.ID, Home: authority, Authority: authority, Epoch: 1, Member: id,
			Installation: invited.Catalog.Installation, Profile: invited.Profile}.Scope()
		out.seats = append(out.seats, invitee{member: id, seat: seat, invited: invited, scope: scope})
		probed, err := seat.Probe(ctx)
		if err != nil {
			return fail(refuse(room.ErrInvalid, "Peer %s accepted %s, but is unreachable at %s: %s", target, id,
				invited.Catalog.URL, worded(err)))
		}
		if probed.Digest != invited.Catalog.Digest {
			return fail(refuse(room.ErrInvalid, "Peer %s changed its catalog for %s during setup. Try creating the room again.", target,
				id))
		}
		member.ID, member.Profile = id, ""
		member.Peer = &room.Peer{Installation: invited.Catalog.Installation, Profile: invited.Profile, URL: invited.Catalog.URL,
			Via: from.Profile, Name: target.Peer.Name}
		out.members = append(out.members, member)
	}
	return out, nil
}

// handBack revokes all seats reserved for an aborted room creation.
func (s seating) handBack(ctx context.Context, runtime *turns.Runtime, id string) error {
	return forgone(ctx, runtime, id, s.seats)
}

// keep persists remote member links for a newly created room. On failure, remaining grants are queued for revocation.
func (s seating) keep(ctx context.Context, runtime *turns.Runtime, store *room.Store, made room.Room) error {
	for i, each := range s.seats {
		catalog, err := json.Marshal(each.invited.Catalog)
		if err == nil {
			err = store.SaveLink(ctx, room.Link{Room: made.ID, Member: each.member, URL: each.invited.Catalog.URL,
				Profile: each.invited.Profile, Scope: each.scope, Grant: each.invited.Grant, Catalog: string(catalog), Status: room.LinkReady})
		}
		if err != nil {
			return besides(err, forgone(ctx, runtime, made.ID, s.seats[i:]))
		}
	}
	return nil
}

// besides joins a secondary error to err when non-nil, preserving err as the primary failure.
func besides(err, more error) error {
	if more == nil {
		return err
	}
	return errors.Join(err, more)
}

// forgone queues grant revocations for unpersisted remote seats.
func forgone(ctx context.Context, runtime *turns.Runtime, id string, seats []invitee) error {
	var errs []error
	for _, each := range seats {
		if err := runtime.Forgo(context.WithoutCancel(ctx), id, each.member, each.seat.URL, each.seat.Grant); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
