package server

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// actor returns the current OS user subject and ownership matching rule for local room callers.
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

// reaches reports whether the request's connection may act on found. A connection whose ticket reaches a single profile acts only on
// rooms whose local members all run in that profile and whose remote members were seated through it, so it never drives the agent of
// a profile its ticket does not reach. The server password, host-wide tickets, and in-process callers reach every room.
func reaches(ctx context.Context, found room.Room) bool {
	for _, member := range found.Members {
		profile := member.Profile
		if member.Remote() {
			profile = member.Peer.Via
		}
		if profile != "" && !server.Reaches(ctx, profile) {
			return false
		}
	}
	return true
}

// admits verifies that the caller owns the room before allowing reads or mutations, claiming ownership at the current epoch if hosted locally.
// Returns room.ErrAuthority if another instance took over, or room.ErrOwner if unowned, owned by another user, or seating a profile the
// request's connection does not reach.
func (v *Verbs) admits(ctx context.Context, found room.Room) error {
	if !reaches(ctx, found) {
		return refuse(room.ErrOwner, "%s seats a profile this connection cannot act for, so it cannot be opened or modified from here.",
			found.Name)
	}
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
	// Re-read owner only to distinguish an unowned room from one owned by another user.
	owner, ok, err := v.store.Owner(ctx, found.ID)
	switch {
	case err != nil:
		return err
	case !ok:
		return refuse(room.ErrOwner, "%s has no local owner, so it cannot be opened or modified.", found.Name)
	case found.Authority == local || !rule(owner, subject):
		return refuse(room.ErrOwner, "%s belongs to another owner, so it cannot be opened or modified.", found.Name)
	}
	return nil
}

// owned iterates over rooms owned by the caller in reverse update order (optionally including disbanded rooms) until look returns false.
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
