package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the store keeps of rooms at most
const (
	// Most members a room seats
	MaxMembers = 128
	// Most bytes the members of a room take as the file keeps them
	maxMembersBytes = 128 << 10
	// MaxName is the character limit for a room's name, a member's or a message author's name, and a takeover's reason. Every icebath that
	// keeps a copy of the room refuses a longer one in its log, so text written there is cut to it with "..."
	MaxName = 200
	// Most rooms, and most events of a log, one read gives
	PageLimit = 500
	// Most rooms that live at once
	maxLive = 256
	// Most disbanded rooms whose logs are kept, the newest first
	maxDisbanded = 512
	// How long the log of a disbanded room is kept. Past it the log is removed and only the id stays, never to be used again
	Retention = 90 * 24 * time.Hour
)

// Source of the sessions members answer in and of the runs that answer, which tells them from every other session and run of this
// computer
const Source = "room"

// One seat of a room: the profile of this computer that answers from it, or the profile of another icebath, and what it is called in
// the room
type Member struct {
	ID string `json:"id"`
	// Profile of this computer that answers, empty for a member of another icebath
	Profile string `json:"profile"`
	// Name it is addressed by with an @ before it
	Handle string `json:"handle"`
	// What a user reads for it, its handle when empty
	Name string `json:"name,omitempty"`
	// Where a member of another icebath answers from, nil for a profile of this computer
	Peer *Peer `json:"peer,omitempty"`
}

// Where a member of another icebath answers from
type Peer struct {
	// Id of that icebath as a host of rooms, and the profile there that answers
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// Address the profile there takes the replies of the room at, as its catalog gave it. Empty while it is not known, as for a member of
	// the icebath a room was taken over from, which is then seated again where that icebath is a peer
	URL string `json:"url"`
	// Profile of this computer whose peer seated it, and the name that profile gives the peer, empty for a member seated otherwise, such
	// as by an icebath the room was continued from
	Via  string `json:"via,omitempty"`
	Name string `json:"name,omitempty"`
}

// Whether the member answers from another icebath
func (m Member) Remote() bool {
	return m.Peer != nil
}

// What answers from the seat as a user reads it: the profile of this computer, or the profile there and the peer it is of
func (m Member) Answers() string {
	if m.Peer == nil {
		return m.Profile
	}
	return m.Peer.Profile + " of " + strs.Filled(m.Peer.Name, m.Peer.Installation)
}

// A room as the store keeps it
type Room struct {
	ID      string
	Name    string
	Members []Member
	// Icebath that hosts it, the only one that writes its log, and how often it changed hands, from 1
	Authority string
	Epoch     int64
	// How often its name or its standing changed, from 1
	Revision int64
	// Seq of the newest event of its log, 0 for an empty one, and the bytes its events take
	Latest int64
	Bytes  int64
	// When it was made, when it last changed, and when it was disbanded, zero while it lives
	Created, Updated, Disbanded time.Time
}

// Whether the room was not disbanded
func (r Room) Live() bool {
	return r.Disbanded.IsZero()
}

// The room as what hosts it names it, which every fenced write of it carries
func (r Room) Binding() Binding {
	return Binding{Room: r.ID, Authority: r.Authority, Epoch: r.Epoch}
}

// The seat of the id, false when the room has none
func (r Room) Member(id string) (Member, bool) {
	for _, member := range r.Members {
		if member.ID == id {
			return member, true
		}
	}
	return Member{}, false
}

// A room to make: its id, one made for it when empty, its name and its members
type Spec struct {
	ID      string
	Name    string
	Members []Member
}

// What is left of a disbanded room
type Tombstone struct {
	Room      string
	Disbanded time.Time
	// The log of the room was removed, and nothing but its id is kept
	Expired bool
	// Event that says it was disbanded, nil for a room disbanded before whose log was removed since
	Event *Event
	// The room was disbanded before this call
	Replayed bool
}

const roomColumns = "id, name, members, authority, epoch, next_seq, event_bytes, revision, created_at, updated_at, disbanded_at"

// The room a row holds
func scanRoom(row scanner) (Room, error) {
	var found Room
	var members string
	var next, created, updated int64
	var disbanded sql.NullInt64
	if err := row.Scan(&found.ID, &found.Name, &members, &found.Authority, &found.Epoch, &next, &found.Bytes, &found.Revision, &created,
		&updated, &disbanded); err != nil {
		return Room{}, err
	}
	if err := json.Unmarshal([]byte(members), &found.Members); err != nil {
		return Room{}, err
	}
	found.Latest, found.Created, found.Updated, found.Disbanded = next-1, time.UnixMilli(created), time.UnixMilli(updated), moment(disbanded)
	return found, nil
}

// Room of the id as the querier reads it, disbanded or not. false when there is no row of it
func roomOf(ctx context.Context, q sqlitex.Querier, id string) (Room, bool, error) {
	found, err := scanRoom(q.QueryRowContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, false, nil
	}
	return found, err == nil, err
}

// Whether the id was a disbanded room's, never to be used again
func retired(ctx context.Context, q sqlitex.Querier, id string) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM retired WHERE room_id = ?)`, id).Scan(&found)
	return found, err
}

// Room of the id that lives, or a disbanded one too when asked: ErrExpired for one whose log was removed, ErrNoRoom for any other that
// is not there
func wanted(ctx context.Context, q sqlitex.Querier, id string, disbanded bool) (Room, error) {
	found, ok, err := roomOf(ctx, q, id)
	if err != nil {
		return Room{}, err
	}
	if ok && (found.Live() || disbanded) {
		return found, nil
	}
	if !ok {
		gone, err := retired(ctx, q, id)
		if err != nil {
			return Room{}, err
		}
		if gone {
			return Room{}, ErrExpired
		}
	}
	return Room{}, ErrNoRoom
}

// Room the binding names, as long as it lives and is still hosted as the binding says: ErrNoRoom for one that is gone or disbanded,
// ErrAuthority for one that changed hands
func hosted(ctx context.Context, q sqlitex.Querier, binding Binding) (Room, error) {
	found, ok, err := roomOf(ctx, q, binding.Room)
	switch {
	case err != nil:
		return Room{}, err
	case !ok || !found.Live():
		return Room{}, ErrNoRoom
	case found.Authority != binding.Authority || found.Epoch != binding.Epoch:
		return Room{}, ErrAuthority
	}
	return found, nil
}

// The name of a room as typed, trimmed. A refusal for one that is empty or too long
func named(text string) (string, error) {
	name := strings.TrimSpace(text)
	if name == "" || utf8.RuneCountInString(name) > MaxName {
		return "", refuse(causeInvalid, "A room has a name of up to %d characters.", MaxName)
	}
	return name, nil
}

// The members as the store keeps them and as its file writes them: each with an id, a profile and a handle of its own shape, no id
// twice, no more of them than a room seats. Who may sit together and what they may be called is the policy's to say
func seated(members []Member) ([]Member, string, error) {
	if len(members) > MaxMembers {
		return nil, "", refuse(causeInvalid, "A room seats %d members at most.", MaxMembers)
	}
	out := make([]Member, 0, len(members))
	seen := map[string]bool{}
	for _, member := range members {
		var err error
		if member.ID, err = ident(member.ID, "member id"); err != nil {
			return nil, "", err
		}
		if member.Peer != nil {
			if member.Profile != "" {
				return nil, "", refuse(causeInvalid, "The member %s answers from another icebath, so it is not a local profile.",
					member.ID)
			}
			if err := member.Peer.check(); err != nil {
				return nil, "", err
			}
		} else if member.Profile, err = ident(member.Profile, "member profile"); err != nil {
			return nil, "", err
		}
		if member.Handle, err = ident(member.Handle, "member handle"); err != nil {
			return nil, "", err
		}
		if member.Name = strings.TrimSpace(member.Name); utf8.RuneCountInString(member.Name) > MaxName {
			return nil, "", refuse(causeInvalid, "The name of a member has %d characters at most.", MaxName)
		}
		if seen[member.ID] {
			return nil, "", refuse(causeInvalid, "The member %s is seated twice. Member ids must be unique in a room.", member.ID)
		}
		seen[member.ID] = true
		out = append(out, member)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, "", err
	}
	if len(encoded) > maxMembersBytes {
		return nil, "", refuse(causeInvalid, "The members of a room take %d bytes at most together.", maxMembersBytes)
	}
	return out, string(encoded), nil
}

// Makes the room, hosted by this installation, its log starting with the event that says so. The room that is there already when it is
// the same one, and false. ErrRoomTaken for an id that holds another room or was a disbanded one's, ErrFull for more rooms than live at
// once
func (s *Store) Create(ctx context.Context, spec Spec) (Room, bool, error) {
	id := strings.TrimSpace(spec.ID)
	if id == "" {
		id = NewID()
	}
	id, err := ident(id, "room id")
	if err != nil {
		return Room{}, false, err
	}
	name, err := named(spec.Name)
	if err != nil {
		return Room{}, false, err
	}
	members, encoded, err := seated(spec.Members)
	if err != nil {
		return Room{}, false, err
	}
	var made Room
	var fresh bool
	err = s.write(ctx, func(t *tx) error {
		made, fresh = Room{}, false
		authority := s.self()
		gone, err := retired(ctx, t, id)
		if err != nil {
			return err
		}
		if gone {
			return refuse(causeRoomTaken, "The id %s belonged to a disbanded room and can't be reused. Give the new room another id.", id)
		}
		existing, ok, err := roomOf(ctx, t, id)
		if err != nil {
			return err
		}
		if ok {
			kept, err := json.Marshal(existing.Members)
			switch {
			case err != nil:
				return err
			case !existing.Live():
				return refuse(causeRoomTaken, "The id %s belonged to a disbanded room and can't be reused. Give the new room another id.", id)
			case existing.Name != name || string(kept) != encoded:
				return refuse(causeRoomTaken, "A room with the id %s already exists with another name or other members. Give the new room "+
					"another id.", id)
			case existing.Authority != authority:
				return refuse(causeRoomTaken, "A room with the id %s already exists, hosted by another icebath. Give the new room another id.", id)
			}
			made = existing
			return nil
		}
		var live int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM rooms WHERE disbanded_at IS NULL`).Scan(&live); err != nil {
			return err
		}
		if live >= maxLive {
			return refuse(causeFull, "This computer keeps %d rooms at most. Disband one you no longer need, then try again.", maxLive)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, epoch, next_seq, event_bytes, revision, created_at, `+
			`updated_at) VALUES (?, ?, ?, ?, 1, 1, 0, 1, ?, ?)`, id, name, encoded, authority, t.stamp(), t.stamp()); err != nil {
			return err
		}
		empty := Room{ID: id, Name: name, Members: members, Authority: authority, Epoch: 1, Revision: 1}
		ids := make([]string, len(members))
		for i, member := range members {
			ids[i] = member.ID
		}
		if _, err := t.put(ctx, empty, "system:room-created", system(), Creation{Name: name, Members: ids}, marginNone); err != nil {
			return err
		}
		if made, _, err = roomOf(ctx, t, id); err != nil {
			return err
		}
		fresh = true
		return nil
	})
	if err != nil {
		return Room{}, false, err
	}
	return made, fresh, nil
}

// Rooms, the one that changed last first: those that live, and the disbanded ones whose logs are kept too when asked, at most limit of
// them after the first offset
func (s *Store) List(ctx context.Context, disbanded bool, limit, offset int) ([]Room, error) {
	if limit < 1 || limit > PageLimit {
		return nil, refuse(causeInvalid, "A list of rooms gives between 1 and %d rooms at once.", PageLimit)
	}
	if offset < 0 {
		return nil, refuse(causeInvalid, "A list of rooms starts at the first room or after it.")
	}
	var out []Room
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE disbanded_at IS NULL OR ? ORDER BY updated_at DESC, id `+
			`LIMIT ? OFFSET ?`, flag(disbanded), limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			found, err := scanRoom(rows)
			if err != nil {
				return err
			}
			out = append(out, found)
		}
		return rows.Err()
	})
	return out, err
}

// The room of the id that lives, or a disbanded one whose log is kept too when asked
func (s *Store) Room(ctx context.Context, id string, disbanded bool) (Room, error) {
	id, err := ident(id, "room id")
	if err != nil {
		return Room{}, err
	}
	var found Room
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = wanted(ctx, q, id, disbanded)
		return err
	})
	return found, err
}

// Rooms this installation hosts that live, by id, as what hosts them names them
func (s *Store) Hosted(ctx context.Context) ([]Binding, error) {
	return s.bindings(ctx, `SELECT id, authority, epoch FROM rooms WHERE disbanded_at IS NULL AND authority = ? ORDER BY id`)
}

// Rooms this installation hosts that have something to do, the one that waited longest first: events the policy has not read, a task
// that has not ended, or one that ended whose outcome is not in the log yet
func (s *Store) Due(ctx context.Context) ([]Binding, error) {
	return s.bindings(ctx, `SELECT r.id, r.authority, r.epoch FROM rooms r WHERE r.disbanded_at IS NULL AND r.authority = ? AND (`+
		`r.next_seq - 1 > COALESCE((SELECT c.through_seq FROM cursors c WHERE c.room_id = r.id), 0) `+
		`OR EXISTS (SELECT 1 FROM tasks t WHERE t.room_id = r.id AND t.status IN ('queued', 'running', 'stopping', 'indeterminate')) `+
		`OR EXISTS (SELECT 1 FROM tasks t WHERE t.room_id = r.id AND t.status IN ('settled', 'failed', 'cancelled', 'deferred') `+
		`AND NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = t.room_id AND p.task_id = t.id AND (`+
		`(t.status = 'deferred' AND p.kind = 'turn.deferred' AND p.generation = t.generation) `+
		`OR (t.status != 'deferred' AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled')))))) ORDER BY r.updated_at, r.id`)
}

// Rooms a query that takes this installation's id gives, each as what hosts it names it
func (s *Store) bindings(ctx context.Context, query string) ([]Binding, error) {
	var out []Binding
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, query, s.self())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var binding Binding
			if err := rows.Scan(&binding.Room, &binding.Authority, &binding.Epoch); err != nil {
				return err
			}
			out = append(out, binding)
		}
		return rows.Err()
	})
	return out, err
}

// Renames a room that lives and writes the event that says so, under the id given, in one write. The room and the event as they are
// when an event of the id renamed it so before, and true. ErrEventTaken for an id that holds another event, ErrAuthority when another
// icebath hosts the room
func (s *Store) Rename(ctx context.Context, binding Binding, event, name string) (Room, Event, bool, error) {
	id, err := ident(binding.Room, "room id")
	if err != nil {
		return Room{}, Event{}, false, err
	}
	if event, err = ident(event, "event id"); err != nil {
		return Room{}, Event{}, false, err
	}
	if name, err = named(name); err != nil {
		return Room{}, Event{}, false, err
	}
	var renamed Room
	var written Event
	var replayed bool
	err = s.write(ctx, func(t *tx) error {
		renamed, written, replayed = Room{}, Event{}, false
		found, err := wanted(ctx, t, id, false)
		if err != nil {
			return err
		}
		existing, ok, err := eventOf(ctx, t, id, event)
		if err != nil {
			return err
		}
		if ok {
			if said, same := existing.Payload.(Renaming); !same || said.Name != name {
				return ErrEventTaken
			}
			renamed, written, replayed = found, existing, true
			return nil
		}
		if found.Authority != binding.Authority || found.Epoch != binding.Epoch {
			return ErrAuthority
		}
		if written, err = t.put(ctx, found, event, system(), Renaming{Name: name}, marginNone); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE rooms SET name = ?, revision = revision + 1 WHERE id = ?`, name, id); err != nil {
			return err
		}
		renamed, _, err = roomOf(ctx, t, id)
		return err
	})
	if err != nil {
		return Room{}, Event{}, false, err
	}
	return renamed, written, replayed, nil
}

// Disbands the room for good: its log ends with the event that says so, its id is never used again, and its log is kept for the
// retention unless the store needs the space sooner. A room disbanded before gives what is left of it, as replayed. ErrAuthority when
// another icebath hosts it
func (s *Store) Disband(ctx context.Context, binding Binding) (Tombstone, error) {
	id, err := ident(binding.Room, "room id")
	if err != nil {
		return Tombstone{}, err
	}
	var left Tombstone
	err = s.write(ctx, func(t *tx) error {
		left = Tombstone{}
		found, ok, err := roomOf(ctx, t, id)
		if err != nil {
			return err
		}
		if !ok {
			var at int64
			err := t.QueryRowContext(ctx, `SELECT retired_at FROM retired WHERE room_id = ?`, id).Scan(&at)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNoRoom
			}
			left = Tombstone{Room: id, Disbanded: time.UnixMilli(at), Expired: true, Replayed: true}
			return err
		}
		if !found.Live() {
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO retired (room_id, retired_at) VALUES (?, ?)`, id,
				found.Disbanded.UnixMilli()); err != nil {
				return err
			}
			left = Tombstone{Room: id, Disbanded: found.Disbanded, Replayed: true}
			said, ok, err := eventOf(ctx, t, id, "system:room-disbanded")
			if ok {
				left.Event = &said
			}
			return err
		}
		if found.Authority != binding.Authority || found.Epoch != binding.Epoch {
			return ErrAuthority
		}
		said, err := t.put(ctx, found, "system:room-disbanded", system(), Disbanding{}, marginLast)
		if err != nil {
			return err
		}
		changed, err := one(t.ExecContext(ctx, `UPDATE rooms SET disbanded_at = ?, revision = revision + 1 WHERE id = ? AND disbanded_at IS `+
			`NULL AND authority = ? AND epoch = ?`, t.stamp(), id, binding.Authority, binding.Epoch))
		if err != nil {
			return err
		}
		if !changed {
			return ErrChanged
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO retired (room_id, retired_at) VALUES (?, ?)`, id, t.stamp()); err != nil {
			return err
		}
		if err := t.forsake(ctx, id); err != nil {
			return err
		}
		if _, err := t.prune(ctx, true, maxStoreBytes); err != nil {
			return err
		}
		_, kept, err := roomOf(ctx, t, id)
		left = Tombstone{Room: id, Disbanded: time.UnixMilli(t.stamp()), Expired: !kept, Event: &said}
		return err
	})
	if err != nil {
		return Tombstone{}, err
	}
	return left, nil
}

// Removes the logs of the disbanded rooms kept past the retention or past the most kept, their ids staying retired. How many went
func (s *Store) Prune(ctx context.Context) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		var err error
		gone, err = t.prune(ctx, true, -1)
		return err
	})
	return gone, err
}

// Tables that keep rows of a room, each by the column that names it, in the order they go when the room does
var dependents = [][2]string{{"transcript", "room_id"}, {"publications", "room_id"}, {"watermarks", "room_id"}, {"active", "room_id"},
	{"threads", "room_id"}, {"cursors", "room_id"}, {"asks", "room_id"}, {"stalls", "room_id"}, {"sessions", "room_id"}, {"tasks", "room_id"},
	{"leases", "room_id"}, {"links", "room_id"}, {"receipts", "room_id"}, {"shares", "room_id"}, {"work", "room_id"}, {"events", "room_id"},
	{"rooms", "id"}}

// Removes disbanded rooms with everything kept of them but their retired ids: those disbanded longer ago than the retention when aged,
// those past the most kept, the newest staying, and the oldest until the events of every room take no more than the budget when it is
// not negative. How many went
func (t *tx) prune(ctx context.Context, aged bool, budget int64) (int, error) {
	picked := map[string]bool{}
	pick := func(query string, args ...any) error {
		rows, err := t.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			picked[id] = true
		}
		return rows.Err()
	}
	if aged {
		if err := pick(`SELECT id FROM rooms WHERE disbanded_at IS NOT NULL AND disbanded_at <= ?`,
			t.now.Add(-Retention).UnixMilli()); err != nil {
			return 0, err
		}
	}
	if err := pick(`SELECT id FROM rooms WHERE disbanded_at IS NOT NULL ORDER BY disbanded_at DESC, id LIMIT -1 OFFSET ?`,
		maxDisbanded); err != nil {
		return 0, err
	}
	if budget >= 0 {
		kept, err := t.bytes(ctx)
		if err != nil {
			return 0, err
		}
		if kept > budget {
			over, err := t.oldest(ctx, kept-budget)
			if err != nil {
				return 0, err
			}
			for _, id := range over {
				picked[id] = true
			}
		}
	}
	if len(picked) == 0 {
		return 0, nil
	}
	ids := make([]any, 0, len(picked))
	for id := range picked {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b any) int { return strings.Compare(a.(string), b.(string)) })
	if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO retired (room_id, retired_at) SELECT id, disbanded_at FROM rooms WHERE id IN (`+
		marks(len(ids))+`) AND disbanded_at IS NOT NULL`, ids...); err != nil {
		return 0, err
	}
	if err := t.forsake(ctx, ids...); err != nil {
		return 0, err
	}
	for _, table := range dependents {
		if _, err := t.ExecContext(ctx, `DELETE FROM `+table[0]+` WHERE `+table[1]+` IN (`+marks(len(ids))+`)`, ids...); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// Bytes the events of every room take together
func (t *tx) bytes(ctx context.Context) (int64, error) {
	var total int64
	err := t.QueryRowContext(ctx, `SELECT COALESCE(SUM(event_bytes), 0) FROM rooms`).Scan(&total)
	return total, err
}

// Disbanded rooms, the one disbanded first first, whose events take at least the excess together, or all of them when they take less
func (t *tx) oldest(ctx context.Context, excess int64) ([]string, error) {
	rows, err := t.QueryContext(ctx, `SELECT id, event_bytes FROM rooms WHERE disbanded_at IS NOT NULL ORDER BY disbanded_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for excess > 0 && rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return nil, err
		}
		out = append(out, id)
		excess -= size
	}
	return out, rows.Err()
}

// Gives the new name to a renamed profile in every room that seats it, so its members go on answering as the profile under its new
// name. How many rooms seat it
func (s *Store) Reseat(ctx context.Context, old, renamed string) (int, error) {
	if err := exact(old, "member profile"); err != nil {
		return 0, err
	}
	if err := exact(renamed, "member profile"); err != nil {
		return 0, err
	}
	var moved int
	err := s.write(ctx, func(t *tx) error {
		moved = 0
		rows, err := t.QueryContext(ctx, `SELECT id, members FROM rooms`)
		if err != nil {
			return err
		}
		rosters := map[string]string{}
		for rows.Next() {
			var id, members string
			if err := rows.Scan(&id, &members); err != nil {
				rows.Close()
				return err
			}
			rosters[id] = members
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for id, kept := range rosters {
			var members []Member
			if err := json.Unmarshal([]byte(kept), &members); err != nil {
				return err
			}
			seats := false
			for i := range members {
				if members[i].Profile == old {
					members[i].Profile, seats = renamed, true
				}
				// A member of another icebath seated through a peer of the profile is reached through that peer under its new name
				if members[i].Peer != nil && members[i].Peer.Via == old {
					members[i].Peer.Via, seats = renamed, true
				}
			}
			if !seats {
				continue
			}
			encoded, err := json.Marshal(members)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE rooms SET members = ?, revision = revision + 1, updated_at = ? WHERE id = ?`,
				string(encoded), t.stamp(), id); err != nil {
				return err
			}
			moved++
		}
		return nil
	})
	return moved, err
}

// Rooms that live and seat the profile, or a member of another icebath reached through a peer of it, by id, which is what keeps a profile
// from being deleted while a room counts on it
func (s *Store) Seating(ctx context.Context, profile string) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE disbanded_at IS NULL ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			found, err := scanRoom(rows)
			if err != nil {
				return err
			}
			if slices.ContainsFunc(found.Members, func(member Member) bool {
				return member.Profile == profile || (member.Peer != nil && member.Peer.Via == profile)
			}) {
				out = append(out, found.ID)
			}
		}
		return rows.Err()
	})
	return out, err
}
