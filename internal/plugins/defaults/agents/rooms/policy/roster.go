package policy

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Seat validates and normalizes a new room roster of 2 to 6 members, defaulting ID and handle from profile.
// It rejects duplicates, reserved handles, and invalid local profiles when seat is non-nil.
func Seat(members []room.Member, seat func(profile string) error) ([]room.Member, error) {
	if len(members) < MinMembers || len(members) > MaxMembers {
		return nil, refused("A room requires %d to %d members, got %d.", MinMembers, MaxMembers, len(members))
	}
	out := make([]room.Member, 0, len(members))
	ids, handles, profiles := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, member := range members {
		member.Profile = strings.TrimSpace(member.Profile)
		answers := member.Profile
		if member.Peer != nil {
			answers = strings.TrimSpace(member.Peer.Profile)
		}
		if answers == "" {
			return nil, refused("Each room member requires a local or peer profile.")
		}
		member.ID = cmp.Or(strings.TrimSpace(member.ID), answers)
		member.Handle = cmp.Or(strings.TrimPrefix(strings.TrimSpace(member.Handle), "@"), answers)
		member.Name = strings.TrimSpace(member.Name)
		id, handle, profile := strings.ToLower(member.ID), strings.ToLower(member.Handle), strings.ToLower(member.Profile)
		if member.Peer != nil {
			profile = strings.ToLower(member.Peer.Installation + "/" + member.Peer.Profile)
		}
		switch {
		case !shaped(member.Handle):
			return nil, refused("%s is not a valid member handle. Handles must start with a letter or digit and use up to %d letters, "+
				"digits, dots, dashes, underscores, or colons.", strconv.Quote(member.Handle), MaxID)
		case everyone()[handle]:
			return nil, refused("@%s is reserved to address all members at once.", member.Handle)
		case handles[handle]:
			return nil, refused("Duplicate handle @%s. Handles must be unique (case-insensitive).", member.Handle)
		case ids[id]:
			return nil, refused("Duplicate member ID %s. IDs must be unique (case-insensitive).", member.ID)
		case profiles[profile]:
			return nil, refused("Profile %s is already seated. Each profile can only appear once in a room.", member.Answers())
		}
		if seat != nil && member.Peer == nil {
			if err := seat(member.Profile); err != nil {
				return nil, err
			}
		}
		ids[id], handles[handle], profiles[profile] = true, true, true
		out = append(out, member)
	}
	return out, nil
}
