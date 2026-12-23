package room

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// keyed returns case-folded member IDs in first-seen order alongside a map of folded ID to latest Member.
func keyed(roster []Member) ([]string, map[string]Member) {
	order := make([]string, 0, len(roster))
	seats := make(map[string]Member, len(roster))
	for _, member := range roster {
		key := strings.ToLower(member.ID)
		if _, seen := seats[key]; !seen {
			order = append(order, key)
		}
		seats[key] = member
	}
	return order, seats
}

// checkMembers validates a proposed roster edit against the current roster, former rosters, and room settings.
func checkMembers(members, previous []Member, former [][]Member, settings Settings) error {
	order, proposed := keyed(members)
	kept, retained := keyed(previous)
	for _, key := range order {
		member := proposed[key]
		old, ok := retained[key]
		switch {
		case ok && sameSeat(old, member):
			continue
		case member.Remote() && (!ok || !old.Remote()):
			return ErrMemberPeer
		case ok:
			return ErrMemberIdentity
		}
	}
	for _, key := range kept {
		if _, stays := proposed[key]; !stays && retained[key].Remote() {
			return refuse(causeMemberPeer, "Remote members cannot be removed from a room. Create a new room without "+
				"that member instead.")
		}
	}
	added := map[string]Member{}
	handles := map[string]string{}
	for _, key := range order {
		if _, ok := retained[key]; !ok {
			added[key] = proposed[key]
			handles[strings.ToLower(proposed[key].Handle)] = proposed[key].ID
		}
	}
	if len(added) > 0 {
		for _, roster := range append([][]Member{previous}, former...) {
			for _, old := range roster {
				if owner, ok := handles[strings.ToLower(old.Handle)]; ok && owner != old.ID {
					return refuse(causeMemberIdentity, "A former member's handle cannot be reused by a different member.")
				}
				member, ok := added[strings.ToLower(old.ID)]
				if ok && (old.ID != member.ID || old.Profile != member.Profile || old.Handle != member.Handle ||
					old.Peer != nil && (member.Peer == nil || *old.Peer != *member.Peer)) {
					return refuse(causeMemberIdentity, "A former member's identity cannot be reused by a different member.")
				}
			}
		}
	}
	if settings.Routing == RoutingLead && !slices.ContainsFunc(members, func(member Member) bool { return member.ID == settings.Lead }) {
		return ErrMemberLead
	}
	return nil
}

// formerRosters returns previous rosters from prior room.members_changed events, newest first.
func formerRosters(ctx context.Context, q sqlitex.Querier, room string) ([][]Member, error) {
	edits, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind = ? ORDER BY seq DESC`, room, KindMembers)
	if err != nil {
		return nil, err
	}
	out := make([][]Member, len(edits))
	for i, edit := range edits {
		out[i] = edit.Payload.(Membership).Previous
	}
	return out, nil
}

// ReplaceMembers atomically updates the room member roster, fenced on revision, latest sequence, and idle room state.
// Replays matching the stored room.members_changed event return the current room and true.
func (s *Store) ReplaceMembers(ctx context.Context, binding Binding, event string, members []Member, revision, latest int64,
	ready bool) (Room, bool, error) {
	room, err := ident(binding.Room, "room id")
	if err != nil {
		return Room{}, false, err
	}
	if event, err = ident(event, "event id"); err != nil {
		return Room{}, false, err
	}
	if binding.Epoch < 1 {
		return Room{}, false, refuse(causeInvalid, "Roster updates require a 1-based host epoch.")
	}
	if err := exact(binding.Authority, "host icebath id"); err != nil {
		return Room{}, false, err
	}
	if revision < 1 || latest < 0 {
		return Room{}, false, refuse(causeInvalid, "Roster updates require a 1-based room revision and a non-negative log position.")
	}
	roster, encoded, err := seated(members)
	if err != nil {
		return Room{}, false, err
	}
	binding.Room = room
	var edited Room
	var replayed bool
	err = s.write(ctx, func(t *tx) error {
		edited, replayed = Room{}, false
		found, err := wanted(ctx, t, room, false)
		if err != nil {
			return err
		}
		if found.Authority != binding.Authority || found.Epoch != binding.Epoch {
			return ErrAuthority
		}
		existing, ok, err := eventOf(ctx, t, room, event)
		if err != nil {
			return err
		}
		if ok {
			said, same := existing.Payload.(Membership)
			if !same || said.Revision != revision || !slices.EqualFunc(said.Members, roster, sameSeat) {
				return ErrEventTaken
			}
			edited, replayed = found, true
			return nil
		}
		if found.Revision != revision || found.Latest != latest {
			return ErrMembersChanged
		}
		if slices.EqualFunc(found.Members, roster, sameSeat) {
			edited = found
			return nil
		}
		if !ready {
			return ErrMembersBusy
		}
		former, err := formerRosters(ctx, t, room)
		if err != nil {
			return err
		}
		settings, err := settingsOf(ctx, t, room)
		if err != nil {
			return err
		}
		if err := checkMembers(roster, found.Members, former, settings); err != nil {
			return err
		}
		// Validate payload before committing so replicas enforce identical checks.
		edit := Membership{Previous: found.Members, Members: roster, Revision: revision}
		if err := edit.check(); err != nil {
			return err
		}
		draft := Draft{Binding: binding, ID: event, Payload: edit, After: latest, Fenced: true}
		if _, _, err := t.append(ctx, draft, system()); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE rooms SET members = ?, revision = revision + 1 WHERE id = ?`, encoded, room); err != nil {
			return err
		}
		edited, _, err = roomOf(ctx, t, room)
		return err
	})
	if err != nil {
		return Room{}, false, err
	}
	return edited, replayed, nil
}

// Rosters returns the active room roster at the time each event in logged was written.
// Supports disbanded rooms with retained logs.
func (s *Store) Rosters(ctx context.Context, room string, logged []Event) ([][]Member, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return nil, err
	}
	out := make([][]Member, len(logged))
	if len(logged) == 0 {
		return out, nil
	}
	first := logged[0].Seq
	for _, event := range logged {
		first = min(first, event.Seq)
	}
	var current []Member
	var edits []Event
	err = s.read(ctx, func(q sqlitex.Querier) error {
		found, err := wanted(ctx, q, room, true)
		if err != nil {
			return err
		}
		current = found.Members
		edits, err = events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind = ? AND seq > ? ORDER BY seq`,
			room, KindMembers, first)
		return err
	})
	if err != nil {
		return nil, err
	}
	for i, event := range logged {
		next := slices.IndexFunc(edits, func(edit Event) bool { return edit.Seq > event.Seq })
		if next < 0 {
			out[i] = current
			continue
		}
		out[i] = edits[next].Payload.(Membership).Previous
	}
	return out, nil
}
