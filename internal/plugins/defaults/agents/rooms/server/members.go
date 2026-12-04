package server

import (
	"cmp"
	"context"
	"encoding/json"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/link"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// The members of a room being made, those of other icebaths seated at their peers before the room is
type seating struct {
	members []room.Member
	seats   []invitee
}

// One member of another icebath seated for a room being made: the seat as the room reaches it, and what its icebath answered
type invitee struct {
	member  string
	seat    link.Seat
	invited link.Invited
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
			out.handBack(ctx)
			return seating{}, ruled(err)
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
		seat := link.Seat{URL: invited.Catalog.URL, Grant: invited.Grant, Env: cfg.Getenv}
		out.seats = append(out.seats, invitee{member: id, seat: seat, invited: invited})
		if invited.Catalog.URL == "" {
			return fail(refuse(room.ErrInvalid, "%s", invited.Catalog.Unreachable()))
		}
		probed, err := seat.Probe(ctx)
		if err != nil {
			return fail(refuse(room.ErrInvalid, "The peer %s seated %s, but it can't be reached at the address it gives, %s: %s", target, id,
				invited.Catalog.URL, worded(err)))
		}
		if probed.Digest != invited.Catalog.Digest {
			return fail(refuse(room.ErrInvalid, "The peer %s changed what it offers of %s while it was seated. Make the room again.", target,
				id))
		}
		member.ID, member.Profile = id, ""
		member.Peer = &room.Peer{Installation: invited.Catalog.Installation, Profile: invited.Profile, URL: invited.Catalog.URL,
			Via: from.Profile, Name: target.Peer.Name}
		out.members = append(out.members, member)
	}
	return out, nil
}

// Hands back the seats given for a room that is not made, which the icebaths of the members take nothing of from then on
func (s seating) handBack(ctx context.Context) {
	for _, each := range s.seats {
		if err := each.seat.Revoke(context.WithoutCancel(ctx)); err != nil {
			log.Info().Str("member", each.member).Err(err).Msg("A seat granted for a room that was not created could not be returned, so it expires")
		}
	}
}

// Keeps how the room made reaches each member of another icebath. A room made again under its id keeps the newest grant of each seat,
// which serves for the seat as the one before did
func (s seating) keep(ctx context.Context, store *room.Store, made room.Room) error {
	for _, each := range s.seats {
		catalog, err := json.Marshal(each.invited.Catalog)
		if err != nil {
			return err
		}
		if err := store.SaveLink(ctx, room.Link{Room: made.ID, Member: each.member, URL: each.invited.Catalog.URL,
			Grant: each.invited.Grant, Catalog: string(catalog), Status: room.LinkReady}); err != nil {
			return err
		}
	}
	return nil
}
