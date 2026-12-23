package rooms

import (
	"context"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Reports peer dependencies for rooms and describes room-related peer API capabilities.
type counted struct {
	store *room.Store
}

func registerPeers(registry *peers.Registry, store *room.Store) {
	registry.Register(counted{store: store})
}

// Needs lists rooms shared with the peer or containing members hosted through the peer.
func (c counted) Needs(cfg *config.Config, peer string) []string {
	ctx := context.Background()
	var out []string
	shares, err := c.store.SharesWith(ctx, cfg.Profile(), peer)
	if err != nil {
		log.Warn().Err(err).Str("peer", peer).Msg("Could not read rooms shared with peer")
	}
	for _, share := range shares {
		if found, err := c.store.Room(ctx, share.Room, true); err == nil {
			out = append(out, "room "+found.Name+" shared with it")
		}
	}
	seating, err := c.store.Through(ctx, cfg.Profile(), peer)
	if err != nil {
		log.Warn().Err(err).Str("peer", peer).Msg("Could not read rooms with members on peer")
	}
	for _, name := range seating {
		out = append(out, "room "+name+" with a member on it")
	}
	return out
}

// Routes describes the room-related peer API capabilities by route name.
func (counted) Routes() map[string]string {
	return map[string]string{"room_members_invitation": "join your rooms", "rooms_sync": "sync rooms you share with it"}
}
