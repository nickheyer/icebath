package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The store keeps rooms within these limits
const (
	// MaxMembers caps the members in one room
	MaxMembers = 128
	// maxMembersBytes caps the stored bytes for the members in one room
	maxMembersBytes = 128 << 10
	// MaxName caps the characters in a room name, a member name, a message author name and a takeover reason. Every icebath that keeps
	// a copy of the room refuses a longer name in its log, so text written there is cut to this limit with "..."
	MaxName = 200
	// PageLimit caps the rooms in one list read and the events in one log read
	PageLimit = 500
	// maxLive caps the live rooms at once
	maxLive = 256
	// maxDisbanded caps the disbanded rooms with kept logs, and the newest stay
	maxDisbanded = 512
	// Retention is how long the log for a disbanded room stays. After it the store removes the log and keeps the id, which is never used
	// again
	Retention = 90 * 24 * time.Hour
	// owedPerMember and owedTotal cap the grant revokes owed to one member and to every member together. When the table is full the
	// store first deletes the expired rows
	owedPerMember = 4
	owedTotal     = 512
	// owedHorizon caps how long a revoke stays owed at the full time a seat grant serves: a day to start replies, then a month to follow
	// them. A revoke that never lands is tried again until its grant expires, because the grant passes at its member icebath until then
	owedHorizon = 31 * 24 * time.Hour
)

// Source labels the member sessions and the runs that answer in rooms, which sets them apart from every other session and run on this
// computer
const Source = "room"

// Member is one seat in a room: the profile on this computer that answers from it, or the profile on another icebath, and the seat
// name in the room
type Member struct {
	ID string `json:"id"`
	// Profile is the local profile that answers. A member on another icebath has an empty profile
	Profile string `json:"profile"`
	// Handle is the name that addresses the member after an @
	Handle string `json:"handle"`
	// Name is the label a user reads. An empty name shows the handle
	Name string `json:"name,omitempty"`
	// Peer locates a member on another icebath. A local profile has a nil peer
	Peer *Peer `json:"peer,omitempty"`
}

// Peer locates a member on another icebath
type Peer struct {
	// Installation is that icebath as a room host, and Profile is the profile there that answers
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// URL is the address where the remote profile takes the room replies, from its catalog. It stays empty while unknown, like for a
	// member on the icebath a room was taken over from, which gets seated again where that icebath is a peer
	URL string `json:"url"`
	// Via is the local profile with the peer that seated the member, and Name is the peer name in that profile. Both stay empty when the
	// member was seated another way, such as by the icebath that hosted the room before a takeover
	Via  string `json:"via,omitempty"`
	Name string `json:"name,omitempty"`
}

// Remote reports whether the member answers from another icebath
func (m Member) Remote() bool {
	return m.Peer != nil
}

// Answers returns the label a user reads for what answers from the seat: the local profile, or the remote profile and its peer
func (m Member) Answers() string {
	if m.Peer == nil {
		return m.Profile
	}
	return m.Peer.Profile + " of " + strs.Filled(m.Peer.Name, m.Peer.Installation)
}

// Room is a room in the store
type Room struct {
	ID      string
	Name    string
	Members []Member
	// Authority is the icebath that hosts the room and alone writes its log. Epoch counts the hosts, from 1
	Authority string
	Epoch     int64
	// Revision counts the room changes from 1: renames, roster edits, profile renames that reseat a member, host changes and the
	// disbanding
	Revision int64
	// Latest is the seq for the newest log event and is 0 when the log is empty. Bytes is the size that the events take
	Latest int64
	Bytes  int64
	// The room times are Created, Updated and Disbanded. Disbanded is zero while the room lives
	Created, Updated, Disbanded time.Time
}

// Live reports whether the room was not disbanded
func (r Room) Live() bool {
	return r.Disbanded.IsZero()
}

// Binding returns the room with its host and epoch, which every fenced write to it carries
func (r Room) Binding() Binding {
	return Binding{Room: r.ID, Authority: r.Authority, Epoch: r.Epoch}
}

// Member returns the seat with the id, and false when the room has no such seat
func (r Room) Member(id string) (Member, bool) {
	for _, member := range r.Members {
		if member.ID == id {
			return member, true
		}
	}
	return Member{}, false
}

// Spec describes a room to make: the id, with one made up when it is empty, the name and the members. A non-nil Owner claims the room
// for its actor in the same write
type Spec struct {
	ID      string
	Name    string
	Members []Member
	Owner   *OwnerClaim
}

// Tombstone is the remainder of a disbanded room
type Tombstone struct {
	Room      string
	Disbanded time.Time
	// Expired reports whether the store removed the room log and keeps only the id
	Expired bool
	// Event is the disbanding event. It stays nil when the room was disbanded earlier and its log was removed
	Event *Event
	// Replayed reports whether the room was already disbanded before this call
	Replayed bool
}

const roomColumns = "id, name, members, authority, epoch, next_seq, event_bytes, revision, created_at, updated_at, disbanded_at"

// scanRoom reads the room in a row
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

// roomOf reads the room with the id through the querier, disbanded or not, and returns false when the room has no row
func roomOf(ctx context.Context, q sqlitex.Querier, id string) (Room, bool, error) {
	found, err := scanRoom(q.QueryRowContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, false, nil
	}
	return found, err == nil, err
}

// retired reports whether the id belonged to a disbanded room and is never used again
func retired(ctx context.Context, q sqlitex.Querier, id string) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM retired WHERE room_id = ?)`, id).Scan(&found)
	return found, err
}

// wanted returns the live room with the id, or a disbanded room too when asked. It refuses ErrExpired for a room with a removed log,
// and ErrNoRoom for any other missing room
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

// hosted returns the room in the binding while it lives under the binding host and epoch. It refuses ErrNoRoom for a missing or
// disbanded room, and ErrAuthority for a room that moved to another host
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

// named returns the typed room name, trimmed of the whitespace Python's str.strip trims, and refuses an empty name or a name that is too
// long
func named(text string) (string, error) {
	name := jsonx.PyStrip(text)
	if name == "" || utf8.RuneCountInString(name) > MaxName {
		return "", refuse(causeInvalid, "A room has a name of up to %d characters.", MaxName)
	}
	return name, nil
}

// seated returns the members in their stored form and the stored text for them: each with a well formed id, profile and handle, no id
// twice, and no more members than a room seats. The policy decides who may sit together and which names they may use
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
		} else if member.Profile = jsonx.PyStrip(member.Profile); profiled(member.Profile) != nil {
			return nil, "", profiled(member.Profile)
		}
		if member.Handle, err = ident(member.Handle, "member handle"); err != nil {
			return nil, "", err
		}
		if member.Name = jsonx.PyStrip(member.Name); utf8.RuneCountInString(member.Name) > MaxName {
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

// Create makes the room, hosted by this installation, with a log that starts with the creation event. With an owner claim in the
// spec, the claim runs first in the same write, behind the epoch fence: a room id that has no owner and that the store never held gets
// the claiming actor as its owner, and any other room id needs a stored owner that belongs to the actor, otherwise ErrOwner. The claim
// and the room commit or roll back together. It returns the existing room and false when that room is the same room, and refuses
// ErrRoomTaken for an id that belongs to another room, to a disbanded room or to the copy of a room another icebath shares with this
// one, and ErrFull when too many rooms live at once
func (s *Store) Create(ctx context.Context, spec Spec) (Room, bool, error) {
	id := jsonx.PyStrip(spec.ID)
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
	if spec.Owner != nil {
		if err := checkOwner(spec.Owner.Actor); err != nil {
			return Room{}, false, err
		}
	}
	var made Room
	var fresh bool
	err = s.write(ctx, func(t *tx) error {
		made, fresh = Room{}, false
		authority := s.self()
		if spec.Owner != nil {
			if err := t.claim(ctx, authority, id, *spec.Owner, true); err != nil {
				return err
			}
		}
		gone, err := retired(ctx, t, id)
		if err != nil {
			return err
		}
		if gone {
			return refuse(causeRoomTaken, "The id %s belonged to a disbanded room and can't be reused. Give the new room another id.", id)
		}
		var copied bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM replicas WHERE room_id = ?)`, id).Scan(&copied); err != nil {
			return err
		}
		if copied {
			return refuse(causeRoomTaken, "The id %s belongs to a room another icebath shares with this one. Give the new room another id.", id)
		}
		existing, ok, err := roomOf(ctx, t, id)
		if err != nil {
			return err
		}
		if ok {
			stored, err := json.Marshal(existing.Members)
			switch {
			case err != nil:
				return err
			case !existing.Live():
				return refuse(causeRoomTaken, "The id %s belonged to a disbanded room and can't be reused. Give the new room another id.", id)
			case existing.Name != name || string(stored) != encoded:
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

// List returns rooms, the most recently changed first: the live rooms, plus the disbanded rooms with kept logs when asked, up to limit
// rooms after the first offset rooms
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

// Room returns the live room with the id, or a disbanded room with a kept log too when asked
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

// Claimed returns the newest authority.claimed event at the epoch that the room is hosted at now, and false when no takeover started
// that epoch. A disbanded room with a kept log is readable too when asked
func (s *Store) Claimed(ctx context.Context, id string, disbanded bool) (Event, bool, error) {
	id, err := ident(id, "room id")
	if err != nil {
		return Event{}, false, err
	}
	var claim Event
	var ok bool
	err = s.read(ctx, func(q sqlitex.Querier) error {
		claim, ok = Event{}, false
		found, err := wanted(ctx, q, id, disbanded)
		if err != nil {
			return err
		}
		claims, err := events(ctx, q, `SELECT `+eventColumns+` FROM events WHERE room_id = ? AND kind = ? AND epoch = ? ORDER BY seq DESC `+
			`LIMIT 1`, found.ID, KindClaim, found.Epoch)
		if err != nil {
			return err
		}
		if len(claims) > 0 {
			claim, ok = claims[0], true
		}
		return nil
	})
	if err != nil {
		return Event{}, false, err
	}
	return claim, ok, nil
}

// Hosted returns the live rooms that this installation hosts, by id, each with its host and epoch
func (s *Store) Hosted(ctx context.Context) ([]Binding, error) {
	return s.bindings(ctx, `SELECT id, authority, epoch FROM rooms WHERE disbanded_at IS NULL AND authority = ? ORDER BY id`)
}

// Due returns the rooms that this installation hosts with work to do, the longest waiting first: events the policy has not read, a task
// that has not ended, or an ended task with an outcome missing from the log
func (s *Store) Due(ctx context.Context) ([]Binding, error) {
	return s.bindings(ctx, `SELECT r.id, r.authority, r.epoch FROM rooms r WHERE r.disbanded_at IS NULL AND r.authority = ? AND (`+
		`r.next_seq - 1 > COALESCE((SELECT c.through_seq FROM cursors c WHERE c.room_id = r.id), 0) `+
		`OR EXISTS (SELECT 1 FROM tasks t WHERE t.room_id = r.id AND t.status IN ('queued', 'running', 'stopping', 'indeterminate')) `+
		`OR EXISTS (SELECT 1 FROM tasks t WHERE t.room_id = r.id AND t.status IN ('settled', 'failed', 'cancelled', 'deferred') `+
		`AND NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = t.room_id AND p.task_id = t.id AND (`+
		`(t.status = 'deferred' AND p.kind = 'turn.deferred' AND p.generation = t.generation) `+
		`OR (t.status != 'deferred' AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled')))))) ORDER BY r.updated_at, r.id`)
}

// bindings returns the rooms that a query taking this installation's id reads, each with its host and epoch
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

// Rename renames a live room and writes the renaming event under the given event id, in one write. It returns the room and the event
// with true when an event with that id already renamed the room to the same name, and refuses ErrEventTaken for an id with another
// event and ErrAuthority when another icebath hosts the room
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

// Disband disbands the room for good: the log ends with the disbanding event, the id is never used again, and the log stays for the
// retention unless the store needs the space sooner. The room member homes and attempt homes go in the same write. A room disbanded
// earlier returns its tombstone as replayed. It refuses ErrAuthority when another icebath hosts the room, and ErrHeldGrants while the
// room still holds an unexpired member grant waiting for revocation, after deleting the held grants that expired. The grant of every
// link the room still keeps is owed to be revoked in the same write, and refuses ErrOwedFull when it can't be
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
		var held bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM owed WHERE room_id = ? AND held = 1 AND expires_at > ?)`, id,
			t.stamp()).Scan(&held); err != nil {
			return err
		}
		if held {
			return ErrHeldGrants
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM owed WHERE room_id = ? AND held = 1 AND expires_at <= ?`, id, t.stamp()); err != nil {
			return err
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
		for _, table := range []string{"homes", "attempt_homes"} {
			if _, err := t.ExecContext(ctx, `DELETE FROM `+table+` WHERE room_id = ?`, id); err != nil {
				return err
			}
		}
		// A link saved since the caller retired the links is owed here, in the write that ends the room
		if _, err := t.retireLinks(ctx, id, true, nil); err != nil {
			return err
		}
		if err := t.forsake(ctx, id); err != nil {
			return err
		}
		if _, err := t.prune(ctx, true, maxStoreBytes); err != nil {
			return err
		}
		_, stays, err := roomOf(ctx, t, id)
		left = Tombstone{Room: id, Disbanded: time.UnixMilli(t.stamp()), Expired: !stays, Event: &said}
		return err
	})
	if err != nil {
		return Tombstone{}, err
	}
	return left, nil
}

// Prune removes the logs for disbanded rooms kept past the retention or past the cap, and their ids stay retired. It returns how many
// rooms it removed
func (s *Store) Prune(ctx context.Context) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		var err error
		gone, err = t.prune(ctx, true, -1)
		return err
	})
	return gone, err
}

// dependents lists the tables with room rows, each with its room column, in deletion order. The rooms row goes last. The work tables
// also follow the rooms row through the cascade on their links
var dependents = [][2]string{{"transcript", "room_id"}, {"publications", "room_id"}, {"watermarks", "room_id"}, {"active", "room_id"},
	{"threads", "room_id"}, {"cursors", "room_id"}, {"asks", "room_id"}, {"stalls", "room_id"}, {"sessions", "room_id"}, {"tasks", "room_id"},
	{"leases", "room_id"}, {"links", "room_id"}, {"receipts", "room_id"}, {"shares", "room_id"}, {"homes", "room_id"},
	{"attempt_homes", "room_id"}, {"router_claims", "room_id"}, {"work_sends", "room_id"}, {"work", "room_id"}, {"events", "room_id"},
	{"rooms", "id"}}

// prune removes disbanded rooms with every row they have except their retired ids: when aged, the rooms disbanded longer ago than the
// retention, then the rooms past the cap while the newest stay, and, when the budget is not negative, the earliest disbanded rooms
// until the events in every room take no more than the budget. It returns how many rooms it removed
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
		stored, err := t.bytes(ctx)
		if err != nil {
			return 0, err
		}
		if stored > budget {
			over, err := t.oldest(ctx, stored-budget)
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
	// The transport bindings of the sessions the rooms noted go with those sessions
	if _, err := t.ExecContext(ctx, `DELETE FROM transports WHERE session IN (SELECT session FROM sessions WHERE room_id IN (`+
		marks(len(ids))+`))`, ids...); err != nil {
		return 0, err
	}
	for _, table := range dependents {
		if _, err := t.ExecContext(ctx, `DELETE FROM `+table[0]+` WHERE `+table[1]+` IN (`+marks(len(ids))+`)`, ids...); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// bytes returns the bytes that the events in every room take together
func (t *tx) bytes(ctx context.Context) (int64, error) {
	var total int64
	err := t.QueryRowContext(ctx, `SELECT COALESCE(SUM(event_bytes), 0) FROM rooms`).Scan(&total)
	return total, err
}

// oldest returns disbanded rooms, the earliest disbanded first, until their events add up to the excess, or every disbanded room when
// they add up to less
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

// Reseat gives the new name to a renamed profile in every room that seats it, so its members keep answering as the renamed profile. It
// returns how many rooms seat the profile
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
		for id, stored := range rosters {
			var members []Member
			if err := json.Unmarshal([]byte(stored), &members); err != nil {
				return err
			}
			seats := false
			for i := range members {
				if members[i].Profile == old {
					members[i].Profile, seats = renamed, true
				}
				// A remote member that a peer in the profile seated keeps its route through that peer under the new profile name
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

// Seating returns, by id, the live rooms that seat the profile, or a remote member reached through a peer in the profile. These rooms
// keep the profile from being deleted while a room counts on it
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

// GrantDigest returns the SHA-256 hex digest of a member grant, the non-secret key that an owed revoke is stored and logged under
func GrantDigest(grant string) string {
	sum := sha256.Sum256([]byte(grant))
	return hex.EncodeToString(sum[:])
}

// HardExpiry returns when a seat grant and every grant renewal stop serving, read from the unsigned grant claims without the signing
// key: the horizon claim, otherwise the expires claim. A grant that can't be read counts as serving until now plus owedHorizon, the full
// time a grant may serve
func HardExpiry(grant string, now time.Time) time.Time {
	if ends, ok := grantEnd(grant); ok {
		return ends
	}
	return now.Add(owedHorizon)
}

// grantEnd reads the horizon claim, otherwise the expires claim, from a grant in the form that seats sign: the URL-safe base64 claims,
// a dot, and the URL-safe base64 signature. Every seat grant has an expires claim, so a grant without one can't be read. It returns
// false when the grant can't be read
func grantEnd(grant string) (time.Time, bool) {
	encoded, signature, ok := strings.Cut(grant, ".")
	if !ok {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return time.Time{}, false
	}
	if _, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(signature, "=")); err != nil {
		return time.Time{}, false
	}
	var claims map[string]json.RawMessage
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, false
	}
	expires, ok := millis(claims["expires"])
	if !ok {
		return time.Time{}, false
	}
	if _, given := claims["horizon"]; !given {
		return time.UnixMilli(expires), true
	}
	horizon, ok := millis(claims["horizon"])
	return time.UnixMilli(horizon), ok
}

// millis reads a claim that counts milliseconds since 1970. It returns false when the claim is missing, null or not a number
func millis(raw json.RawMessage) (int64, bool) {
	var value *float64
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == nil {
		return 0, false
	}
	return int64(*value), true
}
