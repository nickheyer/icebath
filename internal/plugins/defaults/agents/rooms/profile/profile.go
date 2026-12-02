package profile

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	roomsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rooms named in the sentence that keeps a profile from being deleted, the rest counted
const named = 3

// The rooms as profiles come and go: a profile a room seats is not deleted from under the room, a renamed one keeps its seats and its
// place among the profiles a new room may seat under its new name, and a deleted one leaves that list. The rooms are shared by every
// profile, so none of this lies in the profile's folder. The replies of a profile's members end through the runner host, whose registrant
// the runtime is
type registrant struct {
	config *config.Config
	store  *room.Store
}

func Register(registry *profile.Registry, cfg *config.Config, store *room.Store) {
	registry.Register(registrant{config: cfg, store: store})
}

// Names the rooms that seat the profile, which a delete would leave with a member nothing answers for. Rooms that can't be read keep the
// profile too, as a delete is for good and a room that seats it may be among them
func (r registrant) Needs(name string) string {
	ctx := context.Background()
	seating, err := r.store.Seating(ctx, name)
	if err != nil {
		return fmt.Sprintf("The rooms could not be read, so a room may still seat the profile %s. %s", name, strs.Sentence(err.Error()))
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
		return fmt.Sprintf("The profile %s, or a peer of it, is a member of the room %s. Disband the room in /rooms, then delete the "+
			"profile.", name, names[0])
	}
	return fmt.Sprintf("The profile %s, or a peer of it, is a member of the rooms %s. Disband them in /rooms, then delete the profile.",
		name, strs.AndMore(names, named))
}

// Names the rooms shared with peers through the profile, which its peers go with: the rooms would no longer reach them
func (r registrant) shared(ctx context.Context, name string) string {
	shares, err := r.store.Shares(ctx, "")
	if err != nil {
		return fmt.Sprintf("The rooms could not be read, so a room may still be shared through the profile %s. %s", name,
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
	return fmt.Sprintf("Rooms are shared with peers of the profile %s: %s. Unshare them in /rooms, then delete the profile.", name,
		strs.AndMore(rooms, named))
}

// Takes the profile out of the profiles a new room may seat, and hands back the seats it held in rooms of other icebaths, which have
// nothing of it to reach any more. No room seats it by then, as a profile a room seats is not deleted
func (r registrant) Delete(name string) error {
	var errs []error
	if _, err := r.store.Unseat(context.Background(), name); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	}
	if err := settle(r.config, name, ""); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the settings of the rooms", Err: err})
	}
	return errors.Join(errs...)
}

// Gives the new name to the profile's seat in every room, to the members it seated through its peers, to the rooms it shares with them
// and to its place among the profiles a new room may seat, saying how many rooms seat it. The seats it held in rooms of other icebaths
// are handed back, as those icebaths reach it at its old name: they seat it anew once their peer names it under the new one
func (r registrant) Move(old, renamed string) ([]string, error) {
	ctx := context.Background()
	var errs []error
	var lines []string
	seats, err := r.store.Reseat(ctx, old, renamed)
	if err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	}
	if seats > 0 {
		lines = append(lines, "Moved its seat in "+strs.Count(seats, "room")+" to the new name.")
	}
	if shares, err := r.store.Reshare(ctx, old, renamed); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	} else if shares > 0 {
		lines = append(lines, "Moved "+strs.Count(shares, "room")+" it shares with its peers to the new name.")
	}
	if gone, err := r.store.Unseat(ctx, old); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the rooms", Err: err})
	} else if gone > 0 {
		lines = append(lines, "Handed back its seat in "+strs.Count(gone, "room")+" of other icebaths, which reach it by its old name: they "+
			"seat it again once their peer names it "+renamed+".")
	}
	if err := settle(r.config, old, renamed); err != nil {
		errs = append(errs, &profile.StoreError{Store: "the settings of the rooms", Err: err})
	}
	return lines, errors.Join(errs...)
}

// Puts the new name, or none for a profile deleted, in the place of the profile among the profiles a new room may seat. A deleted profile
// that was the only one named stays, as a list that names none lets a room seat every profile. The setting is changed as it is written: a
// profile named by a reference to a variable is the variable's to change, so the reference stays as it is written
func settle(cfg *config.Config, name, renamed string) error {
	allowed := cast.ToStringSlice(cfg.Written(roomsconfig.Profiles))
	if !slices.Contains(allowed, name) {
		return nil
	}
	var kept []string
	for _, each := range allowed {
		switch {
		case each != name:
			kept = append(kept, each)
		case renamed != "":
			kept = append(kept, renamed)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return cfg.Set(roomsconfig.Profiles, strs.Unique(kept))
}
