package server

import (
	"context"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	roomsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/rooms/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// Demote hands a locally hosted room to the icebath observed hosting it at a newer epoch. It records the loss in the room log, adopts
// that host and epoch so nothing more commits here, recalls remote seats, and stops local work. It reports true when the room was
// already fenced against that host and epoch.
func (v *Verbs) Demote(ctx context.Context, from From, id, authority string, epoch int64) (room.Room, bool, error) {
	authority = strings.TrimSpace(authority)
	self, err := v.store.Authority(ctx)
	if err != nil {
		return room.Room{}, false, err
	}
	switch {
	case authority == "":
		return room.Room{}, false, refuse(room.ErrInvalid, "Name the icebath installation that hosts the room now.")
	case authority == self:
		return room.Room{}, false, refuse(room.ErrInvalid, "Installation %s is this icebath. Name the other icebath that hosts the room now.",
			authority)
	case epoch < 2:
		return room.Room{}, false, refuse(room.ErrInvalid, "A host that took over a room hosts it at epoch 2 or later.")
	}
	found, err := v.store.Room(ctx, id, false)
	if err != nil {
		return room.Room{}, false, err
	}
	if err := v.admits(ctx, found); err != nil {
		return room.Room{}, false, err
	}
	if found.Authority == authority && found.Epoch == epoch {
		return found, true, nil
	}
	if found.Authority != self {
		return room.Room{}, false, refuse(room.ErrAuthority, "%s is not hosted by this icebath, so there is nothing to hand over.",
			found.Name)
	}
	demoted, err := v.store.Demote(ctx, found.ID, authority, epoch)
	if err != nil {
		return room.Room{}, false, err
	}
	log.Info().Str("room", demoted.ID).Str("authority", demoted.Authority).Int64("epoch", demoted.Epoch).
		Msg("Room handed to the icebath hosting it at a newer epoch")
	if err := v.runtime.Recall(ctx, demoted.ID); err != nil {
		log.Warn().Str("room", demoted.ID).Str("authority", demoted.Authority).Err(err).
			Msg("Failed to revoke remote seats after handing over the room")
	}
	v.runtime.Wake()
	v.pump.Wake()
	return demoted, false, nil
}

// demoted handles /rooms demote <room> <installation> <epoch>.
func (v *Verbs) demoted(c *call) (string, error) {
	if len(c.Words) != 3 {
		return "", c.Wrong("Specify the room, the installation ID of the icebath hosting it now, and the epoch it hosts it at.")
	}
	epoch, err := strconv.ParseInt(c.Words[2], 10, 64)
	if err != nil || epoch < 2 {
		return "", c.Wrong("The epoch must be a whole number of 2 or more.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	handed, existed, err := v.Demote(c.ctx, c.from, found.ID, c.Words[1], epoch)
	if err != nil {
		return "", err
	}
	if existed {
		return handed.Name + " was already handed to " + handed.Authority + ".", nil
	}
	return "Handed " + handed.Name + " to " + handed.Authority + ". New messages must go to that icebath.", nil
}

func (s *service) Demote(ctx context.Context, request *roomsv1.DemoteRequest) (*roomsv1.DemoteResponse, error) {
	from, err := s.from(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	handed, existed, err := s.verbs.Demote(ctx, from, request.GetRoom(), request.GetAuthority(), request.GetEpoch())
	if err != nil {
		return nil, failure(err)
	}
	said := lang.Of(ctx)
	state, err := s.verbs.State(ctx, from, handed.ID, false)
	if err != nil {
		return &roomsv1.DemoteResponse{Room: toRoom(said, State{Room: handed}, false), Existed: existed}, nil
	}
	return &roomsv1.DemoteResponse{Room: toRoom(said, state, false), Existed: existed}, nil
}
