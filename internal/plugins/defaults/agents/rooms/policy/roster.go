package policy

import (
	"cmp"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// The roster of a new room: two to six members, the id and the handle of each made from its profile where empty and an @ before a
// handle taken off, every handle one the others can address it by whatever its case and none of all or everyone, and no id, handle or
// profile twice whatever its case, a profile of another icebath told from one of this computer. seat refuses a profile of this computer
// that is not there or may not be seated; nil seats any
func Seat(members []room.Member, seat func(profile string) error) ([]room.Member, error) {
	if len(members) < MinMembers || len(members) > MaxMembers {
		return nil, refused("A room seats %d to %d members, not %d.", MinMembers, MaxMembers, len(members))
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
			return nil, refused("Each member of a room is a profile, of this computer or of a peer, and a member was given none.")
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
			return nil, refused("%s can't be the handle of a member. A handle has up to %d letters, digits, dots, dashes, underscores and "+
				"colons, and starts with a letter or a digit.", strconv.Quote(member.Handle), maxID)
		case everyone[handle]:
			return nil, refused("@%s addresses every member at once, so no member takes it as its handle.", member.Handle)
		case handles[handle]:
			return nil, refused("Two members have the handle @%s. Each member has a handle of its own, whatever its case.", member.Handle)
		case ids[id]:
			return nil, refused("Two members have the id %s. Each member has an id of its own, whatever its case.", member.ID)
		case profiles[profile]:
			return nil, refused("The profile %s is seated twice. A profile takes one seat of a room.", member.Answers())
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
