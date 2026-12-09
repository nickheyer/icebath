package server

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// Who calls a rooms verb, and the rule that tells whether a stored room owner is that caller. icebath has one owner per computer: the
// services answer whoever holds the server password, the HTTP routes whoever holds a profile's key, /rooms whoever a chat lets command,
// and a share or Promote replays changes for the local user. Each of them acts as the operating system user that runs this icebath, so
// the subject is that user, and the rule reads a stored owner stamp as the authority contract reads it with that user as the host
func (v *Verbs) actor() (string, room.OwnerRule, error) {
	subject, err := authority.HostOwner()
	if err != nil {
		return "", nil, err
	}
	host := subject
	rule := func(stored, subject string) bool {
		return authority.SameOwner(stored, subject, &authority.OwnerRule{HostSubject: host})
	}
	return subject, rule, nil
}

// Refuses the caller a room it does not own, before anything else of the room is read or changed. A room this installation hosts has
// its owner claimed behind the store's fence, at the epoch the room was read at, so a room another icebath took over since is refused
// with ErrAuthority. A room row another icebath hosts by now is matched against the owner it keeps, so its owner still reads it, and
// own refuses the changes. room.ErrOwner refuses a room with no owner and a room another owner holds
func (v *Verbs) admits(ctx context.Context, found room.Room) error {
	subject, rule, err := v.actor()
	if err != nil {
		return err
	}
	local, err := v.store.Authority(ctx)
	if err != nil {
		return err
	}
	if found.Authority == local {
		err := v.store.ClaimOwner(ctx, found.Epoch, found.ID, subject, rule)
		if err == nil || !errors.Is(err, room.ErrOwner) {
			return err
		}
	}
	// The owner is read again for a refused claim only to say which refusal it is
	owner, ok, err := v.store.Owner(ctx, found.ID)
	switch {
	case err != nil:
		return err
	case !ok:
		return refuse(room.ErrOwner, "%s has no owner on this computer, so it can't be opened or changed here.", found.Name)
	case found.Authority == local || !rule(owner, subject):
		return refuse(room.ErrOwner, "%s belongs to another owner, so it can't be opened or changed here.", found.Name)
	}
	return nil
}

// Hands each room the caller owns to the look, the one that changed last first, the disbanded ones whose logs are kept too when asked,
// until the look returns false. The store is read from its start, one page of room.PageLimit rooms at a time. A room admits refuses with
// room.ErrOwner is left out, and any other failure of admits ends the walk with it
func (v *Verbs) owned(ctx context.Context, disbanded bool, look func(found room.Room) bool) error {
	for offset := 0; ; offset += room.PageLimit {
		listed, err := v.store.List(ctx, disbanded, room.PageLimit, offset)
		if err != nil {
			return err
		}
		for _, found := range listed {
			err := v.admits(ctx, found)
			if errors.Is(err, room.ErrOwner) {
				continue
			}
			if err != nil {
				return err
			}
			if !look(found) {
				return nil
			}
		}
		if len(listed) < room.PageLimit {
			return nil
		}
	}
}
