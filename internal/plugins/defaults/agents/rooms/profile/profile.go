package profile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/seats"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/turns"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// registrant enforces room constraints when profiles are deleted or renamed and cleans up remote room seats and config entries.
type registrant struct {
	config  *config.Config
	store   *room.Store
	runtime *turns.Runtime
	seats   *seats.Seats
}

func Register(registry *profile.Registry, cfg *config.Config, store *room.Store, runtime *turns.Runtime, seated *seats.Seats) {
	registry.Register(registrant{config: cfg, store: store, runtime: runtime, seats: seated})
}

// Holds reports active room replies, peer traces, or router calls associated with name so idle sleep and profile moves wait.
func (r registrant) Holds(name string) string {
	if r.runtime != nil {
		if why := r.runtime.Holds(name); why != "" {
			return why
		}
	}
	if r.seats != nil {
		if why := r.seats.Holds(name); why != "" {
			return why
		}
	}
	return ""
}

// Needs returns a blocking reason if name is seated in any room, shared with peers, or if rooms cannot be read.
func (r registrant) Needs(name string) string {
	ctx := context.Background()
	seating, err := r.store.Seating(ctx, name)
	if err != nil {
		return fmt.Sprintf("Rooms could not be read, so a room may still use profile %s. %s", name, strs.Sentence(err.Error()))
	}
	if len(seating) == 0 {
		return r.shared(ctx, name)
	}
	names := make([]string, 0, len(seating))
	for _, id := range seating {
		called := id
		if found, err := r.store.Room(ctx, id, false); err == nil {
			called = found.Name
		}
		names = append(names, called)
	}
	if len(names) == 1 {
		return fmt.Sprintf("Profile %s, or one of its peers, is a member of room %s. Disband the room in /rooms, then delete the "+
			"profile.", name, names[0])
	}
	return fmt.Sprintf("Profile %s, or one of its peers, is a member of rooms %s. Disband them in /rooms, then delete the profile.",
		name, strs.And(names))
}

// shared returns a blocking reason if any room is shared with peers through profile name.
func (r registrant) shared(ctx context.Context, name string) string {
	shares, err := r.store.Shares(ctx, "")
	if err != nil {
		return fmt.Sprintf("Rooms could not be read, so a room may still be shared through profile %s. %s", name,
			strs.Sentence(err.Error()))
	}
	var rooms []string
	for _, share := range shares {
		if share.Profile == name && !slices.Contains(rooms, share.Room) {
			rooms = append(rooms, share.Room)
		}
	}
	if len(rooms) == 0 {
		return ""
	}
	return fmt.Sprintf("Rooms are shared through profile %s with peers: %s. Unshare them in /rooms, then delete the profile.", name,
		strs.And(rooms))
}

// Delete removes name from allowed room profiles and revokes its remote room seats.
func (r registrant) Delete(name string) error {
	var errs []error
	if _, err := r.store.Unseat(context.Background(), name); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	}
	if err := settle(r.config, name, ""); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the room settings", Err: err})
	}
	return errors.Join(errs...)
}

// Move updates room seats, shared rooms, and allowed room profiles to renamed, and revokes remote room seats under the old name.
func (r registrant) Move(old, renamed string) ([]string, error) {
	ctx := context.Background()
	var errs []error
	var lines []string
	seats, err := r.store.Reseat(ctx, old, renamed)
	if err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	}
	if seats > 0 {
		lines = append(lines, "Updated seat in "+strs.Count(seats, "room")+" to the new profile name.")
	}
	if shares, err := r.store.Reshare(ctx, old, renamed); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	} else if shares > 0 {
		lines = append(lines, "Updated "+strs.Count(shares, "room")+" shared with peers to the new profile name.")
	}
	if gone, err := r.store.Unseat(ctx, old); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	} else if gone > 0 {
		lines = append(lines, "Released seat in "+strs.Count(gone, "room")+" on remote icebaths that know it by its old name. "+
			"They will re-seat it once their peer setting uses "+renamed+".")
	}
	if err := settle(r.config, old, renamed); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the room settings", Err: err})
	}
	return lines, errors.Join(errs...)
}

// settle replaces or removes name in roomsconfig.Profiles, preserving a single-entry list on delete and leaving env-var references untouched.
func settle(cfg *config.Config, name, renamed string) error {
	kept, named := cfg.Replaced(roomsconfig.Profiles, name, renamed)
	if !named || len(kept) == 0 {
		return nil
	}
	return cfg.Set(roomsconfig.Profiles, kept)
}
