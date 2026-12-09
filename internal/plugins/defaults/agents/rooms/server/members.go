package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
)

// The members of a room being made, those of other icebaths seated at their peers before the room is
type seating struct {
	members []room.Member
	seats   []invitee
}

// One member of another icebath seated for a room being made: the seat as the room reaches it, what its icebath answered, and the scope
// of the seat there, which a revoke of its grant revokes whole
type invitee struct {
	member  string
	seat    link.Seat
	invited link.Invited
	scope   string
}

// Seats each member of the spec that names a peer at that peer of the profile that makes the room, for the room hosted here at its first
// epoch, and checks that its icebath answers at the address it gives. Every other member as it is. A member that can't be seated hands
// back the seats given before it and refuses the room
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
			return fail(refuse(room.ErrInvalid, "This icebath has no peer support, so %s can't be seated.", wanted))
		}
		target, err := v.peers.Target(cfg, wanted)
		if err != nil {
			return fail(err)
		}
		id := cmp.Or(strings.TrimSpace(member.ID), target.Profile, target.Peer.Name)
		invited, err := link.Invite(ctx, target, link.Invitation{Room: spec.ID, Home: authority, Authority: authority, Epoch: 1, Member: id})
		if err != nil {
			return fail(refuse(room.ErrInvalid, "The peer %s did not seat %s: %s", target, id, worded(err)))
		}
		if invited.Catalog.URL == "" {
			// No address of the member's icebath takes the revoke of this grant, so it runs out by itself, and no request of the seat can
			// reach that icebath either
			log.Info().Str("room", spec.ID).Str("member", id).Msg("A seat granted at an icebath with no public address runs out by itself")
			return fail(refuse(room.ErrInvalid, "%s", invited.Catalog.Unreachable()))
		}
		seat := link.Seat{URL: invited.Catalog.URL, Grant: invited.Grant, Env: cfg.Getenv}
		scope := link.Claims{Room: spec.ID, Home: authority, Authority: authority, Epoch: 1, Member: id,
			Installation: invited.Catalog.Installation, Profile: invited.Profile}.Scope()
		out.seats = append(out.seats, invitee{member: id, seat: seat, invited: invited, scope: scope})
		probed, err := seat.Probe(ctx)
		if err != nil {
			return fail(refuse(room.ErrInvalid, "The peer %s seated %s, but it can't be reached at the address it gives, %s: %s", target, id,
				invited.Catalog.URL, worded(err)))
		}
		if probed.Digest != invited.Catalog.Digest {
			return fail(refuse(room.ErrInvalid, "The peer %s changed its offer for %s while it was seated. Create the room again.", target,
				id))
		}
		member.ID, member.Profile = id, ""
		member.Peer = &room.Peer{Installation: invited.Catalog.Installation, Profile: invited.Profile, URL: invited.Catalog.URL,
			Via: from.Profile, Name: target.Peer.Name}
		out.members = append(out.members, member)
	}
	return out, nil
}

// Hands back the seats given for the room of the id that was not made: the grant of each revoked at the icebath of its member by the
// look at the rooms here, which takes nothing of the seat from then on. An error tells of the grants that could not be kept to be revoked
func (s seating) handBack(ctx context.Context, runtime *turns.Runtime, id string) error {
	return forgone(ctx, runtime, id, s.seats)
}

// Keeps how the room made reaches each member of another icebath. A room made again under its id keeps the newest grant of each seat,
// which serves for the seat as the one before did, and a grant before it that serves longer is held until the room is disbanded. A seat
// that could not be kept has its grant and the grants of the seats after it held for the room to revoke, and the error tells why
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

// besides returns the error with what failed beside it, and the error as it is when nothing failed beside it, so a caller still finds
// the refusal it carries
func besides(err, more error) error {
	if more == nil {
		return err
	}
	return errors.Join(err, more)
}

// Has the grant of each seat given for the room of the id revoked at the icebath of its member, as none of them is kept as a link: held
// while the room lives and owed once it is disbanded or gone. An error tells of the grants that could not be kept to be revoked
func forgone(ctx context.Context, runtime *turns.Runtime, id string, seats []invitee) error {
	var errs []error
	for _, each := range seats {
		if err := runtime.Forgo(context.WithoutCancel(ctx), id, each.member, each.seat.URL, each.seat.Grant); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
