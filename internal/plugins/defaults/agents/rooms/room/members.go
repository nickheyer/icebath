package room

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// keyed returns the folded ids in the roster in the order each id first appears, with the seat for each folded id. When two seats fold
// to one id, the later seat counts. Ids and handles are ASCII, so lowercasing them compares them without regard to case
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

// checkMembers refuses a roster edit that breaks a seat rule. Ids and handles compare without regard to case, and the rules run in this
// order. A proposed seat that differs from the kept seat with the same id may not bring in a member from another icebath and may not
// change that kept seat. A kept member from another icebath stays on the roster. When the edit adds members, an added member may not
// reuse a different member's handle from the current roster or a former roster, and an added member that shares an id with a member on
// one of those rosters must match that member's id, profile, handle and remote address exactly. Lead routing needs its lead on the
// proposed roster. Former lists the roster before each earlier roster edit, newest first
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
			return refuse(causeMemberPeer, "A member from another icebath can't be removed from a room. Make a new room without "+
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
					return refuse(causeMemberIdentity, "A former member's handle can't be reused for a different member.")
				}
				member, ok := added[strings.ToLower(old.ID)]
				if ok && (old.ID != member.ID || old.Profile != member.Profile || old.Handle != member.Handle ||
					old.Peer != nil && (member.Peer == nil || *old.Peer != *member.Peer)) {
					return refuse(causeMemberIdentity, "A former member's identity can't be reused for a different member.")
				}
			}
		}
	}
	if settings.Routing == RoutingLead && !slices.ContainsFunc(members, func(member Member) bool { return member.ID == settings.Lead }) {
		return ErrMemberLead
	}
	return nil
}

// formerRosters returns the roster before each roster edit in the room log, newest first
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

// ReplaceMembers replaces the room roster with the members and records the edit as one room.members_changed event by the room itself
// under the event id, in one write fenced on the room revision and the log position that the editor read. The room must live under the
// binding host and epoch. A stored event under the id replays: while that event has the same kind, members and revision, the current
// room comes back with true, and ErrEventTaken refuses any other event. A roster equal to the stored roster writes nothing and comes
// back without the ready check, so an unchanged roster never fences a paused discussion. Ready is the caller's answer, read before the
// call, for whether the room has no work in progress. A changed roster then passes the checkMembers seat rules against the current
// roster, the roster before each earlier edit and the newest settings, and the write appends the event and moves the room revision
// forward. It refuses ErrNoRoom and ErrExpired the way Append does, ErrAuthority when another icebath hosts the room, ErrMembersChanged
// when the revision or the log moved, ErrMembersBusy while the room is not ready, ErrMemberPeer, ErrMemberIdentity and ErrMemberLead
// for a broken seat rule, and ErrFull when the room has no space for the event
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
		return Room{}, false, refuse(causeInvalid, "A roster edit needs the room's host epoch, starting at 1.")
	}
	if err := exact(binding.Authority, "host icebath id"); err != nil {
		return Room{}, false, err
	}
	if revision < 1 || latest < 0 {
		return Room{}, false, refuse(causeInvalid, "A roster edit needs the room revision and log position that the editor read: a "+
			"revision from 1 and a position from 0.")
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
		// The payload passes the same check that every copy of the room runs on the events it receives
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

// Rosters returns, for each logged event, the roster that the room seated when the event was written: the roster before the first roster
// edit after the event, or the current roster when no roster edit follows the event. A log replay reads each event against its own
// roster, so a reply from a member who has left the room stays valid. The events come from the room with the id, in any order, and a
// disbanded room with a kept log is readable too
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
