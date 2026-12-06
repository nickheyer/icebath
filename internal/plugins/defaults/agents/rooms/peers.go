package rooms

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// What the rooms count on a peer for, and the routes of the rooms a check of a peer looks for
type counted struct {
	store *room.Store
}

func registerPeers(registry *peers.Registry, store *room.Store) {
	registry.Register(counted{store: store})
}

// The rooms shared with the peer of the profile, and those that seat a member through it: a room shared with a peer is lost to it once
// the peer goes, and a member seated through it can't be seated again
func (c counted) Needs(cfg *config.Config, peer string) []string {
	ctx := context.Background()
	var out []string
	shares, err := c.store.SharesWith(ctx, cfg.Profile(), peer)
	if err != nil {
		log.Warn().Err(err).Str("peer", peer).Msg("The rooms shared with a peer could not be read")
	}
	for _, share := range shares {
		if found, err := c.store.Room(ctx, share.Room, true); err == nil {
			out = append(out, "the room "+found.Name+" shared with it")
		}
	}
	seating, err := c.store.Through(ctx, cfg.Profile(), peer)
	if err != nil {
		log.Warn().Err(err).Str("peer", peer).Msg("The rooms that seat members of a peer could not be read")
	}
	for _, name := range seating {
		out = append(out, "the room "+name+" that seats a member of it")
	}
	return out
}

// What the routes of the rooms let a peer do, by the names its API lists them under
func (counted) Routes() map[string]string {
	return map[string]string{"room_members_invitation": "take a seat in your rooms", "rooms_sync": "keep rooms you share with it"}
}
