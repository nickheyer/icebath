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

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Room storage limits and retention periods.
const (
	// MaxMembers limits the number of members in a single room.
	MaxMembers = 128
	// maxMembersBytes limits the serialized byte size of a room's member list.
	maxMembersBytes = 128 << 10
	// MaxName limits the character length of room names, member names, author names, and takeover reasons.
	// Replica nodes reject longer names, so values written there are truncated to this limit with "...".
	MaxName = 200
	// PageLimit limits the number of rooms or events returned per paginated read.
	PageLimit = 500
	// maxLive limits the number of concurrent active rooms.
	maxLive = 256
	// maxDisbanded caps the number of disbanded rooms with retained logs (newest kept).
	maxDisbanded = 512
	// Retention specifies how long a disbanded room's log is kept before pruning. Its ID remains retired permanently.
	Retention = 90 * 24 * time.Hour
	// owedPerMember and owedTotal limit queued grant revocations per member and across all members.
	owedPerMember = 4
	owedTotal     = 512
	// owedHorizon caps how long a grant revocation remains queued, matching maximum grant lifetime (1 day dispatch + 30 days status).
	owedHorizon = 31 * 24 * time.Hour
)

// Source identifies room sessions and runs in the shared session/runner subsystems.
const Source = "room"

// Member represents a participant in a room, backed by either a local profile or a remote icebath peer.
type Member struct {
	ID string `json:"id"`
	// Profile is the local profile name (empty for remote members).
	Profile string `json:"profile"`
	// Handle is the @-mention identifier for the member.
	Handle string `json:"handle"`
	// Name is the display label (when empty, Handle is displayed).
	Name string `json:"name,omitempty"`
	// Peer identifies a remote member on another icebath instance (nil for local members).
	Peer *Peer `json:"peer,omitempty"`
}

// Peer locates a remote room member on another icebath instance.
type Peer struct {
	// Installation is the remote host ID, and Profile is the target profile there.
	Installation string `json:"installation"`
	Profile      string `json:"profile"`
	// URL is the remote profile endpoint, or empty when unknown (such as after a room takeover before re-invitation).
	URL string `json:"url"`
	// Via is the local profile configuring the invited peer, and Name is that peer's local alias.
	Via  string `json:"via,omitempty"`
	Name string `json:"name,omitempty"`
}

// Remote reports whether the member runs on another icebath instance.
func (m Member) Remote() bool {
	return m.Peer != nil
}

// Answers returns the display label for the backing profile or remote peer.
func (m Member) Answers() string {
	if m.Peer == nil {
		return m.Profile
	}
	return m.Peer.Profile + " of " + strs.Filled(m.Peer.Name, m.Peer.Installation)
}

// Room represents a room record in the store.
type Room struct {
	ID      string
	Name    string
	Members []Member
	// Authority is the hosting icebath instance ID, and Epoch increments on each host transfer starting at 1.
	Authority string
	Epoch     int64
	// Revision increments on metadata, roster, profile, host, or disband updates starting at 1.
	Revision int64
	// Latest is the sequence number of the last logged event (0 if empty), and Bytes is the total event payload size.
	Latest int64
	Bytes  int64
	// Lifecycle timestamps for the room. Disbanded is zero while active.
	Created, Updated, Disbanded time.Time
}

// Live reports whether the room has not been disbanded.
func (r Room) Live() bool {
	return r.Disbanded.IsZero()
}

// Binding returns the room's host and epoch identifier for fenced writes.
func (r Room) Binding() Binding {
	return Binding{Room: r.ID, Authority: r.Authority, Epoch: r.Epoch}
}

// Member returns the member with the given ID, or false if not found.
func (r Room) Member(id string) (Member, bool) {
	for _, member := range r.Members {
		if member.ID == id {
			return member, true
		}
	}
	return Member{}, false
}

// Spec defines parameters for creating a room. If ID is empty, a random ID is generated.
// When Owner is non-nil, room ownership is claimed atomically in the same transaction.
type Spec struct {
	ID      string
	Name    string
	Members []Member
	Owner   *OwnerClaim
}

// Tombstone represents the state of a disbanded room.
type Tombstone struct {
	Room      string
	Disbanded time.Time
	// Expired reports whether the room's event log has been purged while retaining its retired ID.
	Expired bool
	// Event is the disbanding event, or nil if the log was already purged.
	Event *Event
	// Replayed reports whether the room was already disbanded prior to this call.
	Replayed bool
}

const roomColumns = "id, name, members, authority, epoch, next_seq, event_bytes, revision, created_at, updated_at, disbanded_at"

// scanRoom scans a Room from a query row.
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

// roomOf fetches a room by ID regardless of disband status, returning false if no row exists.
func roomOf(ctx context.Context, q sqlitex.Querier, id string) (Room, bool, error) {
	found, err := scanRoom(q.QueryRowContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, false, nil
	}
	return found, err == nil, err
}

// retired reports whether the room ID is permanently retired from a prior disbanded room.
func retired(ctx context.Context, q sqlitex.Querier, id string) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM retired WHERE room_id = ?)`, id).Scan(&found)
	return found, err
}

// wanted fetches a live room (or a disbanded room when disbanded is true), returning ErrExpired if purged, an ErrUncopied refusal with
// its reason for a copy this icebath removed, or ErrNoRoom if missing.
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
		return Room{}, uncopiedOf(ctx, q, id)
	}
	return Room{}, ErrNoRoom
}

// hosted fetches a live room and verifies that it matches the given host and epoch binding.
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

// named trims whitespace matching Python's str.strip and validates a room name.
func named(text string) (string, error) {
	name := jsonx.PyStrip(text)
	if name == "" || utf8.RuneCountInString(name) > MaxName {
		return "", refuse(causeInvalid, "Room names must be 1 to %d characters.", MaxName)
	}
	return name, nil
}

// seated validates and normalizes a room member list and returns both the normalized slice and its JSON encoding.
func seated(members []Member) ([]Member, string, error) {
	if len(members) > MaxMembers {
		return nil, "", refuse(causeInvalid, "A room can have at most %d members.", MaxMembers)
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
				return nil, "", refuse(causeInvalid, "Remote member %s cannot specify a local profile.",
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
			return nil, "", refuse(causeInvalid, "Member names can have at most %d characters.", MaxName)
		}
		if seen[member.ID] {
			return nil, "", refuse(causeInvalid, "Member %s is listed twice. Member IDs must be unique within a room.", member.ID)
		}
		seen[member.ID] = true
		out = append(out, member)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, "", err
	}
	if len(encoded) > maxMembersBytes {
		return nil, "", refuse(causeInvalid, "Serialized room members cannot exceed %d bytes.", maxMembersBytes)
	}
	return out, string(encoded), nil
}

// Create creates a new hosted room with an initial room.created event, claiming ownership atomically when Owner is set.
// If an identical live room already exists under this host, Create returns it with created=false.
// Returns ErrRoomTaken if the ID belongs to a different, disbanded, or replica room, and ErrFull if maxLive is reached.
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
			return refuse(causeRoomTaken, "Room ID %s belonged to a disbanded room and cannot be reused. Choose another ID.", id)
		}
		var copied bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM replicas WHERE room_id = ?)`, id).Scan(&copied); err != nil {
			return err
		}
		if copied {
			return refuse(causeRoomTaken, "Room ID %s belongs to a room shared by another icebath instance. Choose another ID.", id)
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
				return refuse(causeRoomTaken, "Room ID %s belonged to a disbanded room and cannot be reused. Choose another ID.", id)
			case existing.Name != name || string(stored) != encoded:
				return refuse(causeRoomTaken, "A room with ID %s already exists with a different name or member list. Choose another ID.", id)
			case existing.Authority != authority:
				return refuse(causeRoomTaken, "A room with ID %s already exists on another icebath instance. Choose another ID.", id)
			}
			made = existing
			return nil
		}
		var live int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM rooms WHERE disbanded_at IS NULL`).Scan(&live); err != nil {
			return err
		}
		if live >= maxLive {
			return refuse(causeFull, "This computer supports at most %d active rooms. Disband an unused room and try again.", maxLive)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, epoch, next_seq, event_bytes, revision, created_at, `+
			`updated_at) VALUES (?, ?, ?, ?, 1, 1, 0, 1, ?, ?)`, id, name, encoded, authority, t.stamp(), t.stamp()); err != nil {
			return err
		}
		// A room made here clears the removal record that an earlier copy with the same ID left.
		if _, err := t.ExecContext(ctx, `DELETE FROM uncopied WHERE room_id = ?`, id); err != nil {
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

// List returns rooms ordered by most recently updated, optionally including disbanded rooms with retained logs.
func (s *Store) List(ctx context.Context, disbanded bool, limit, offset int) ([]Room, error) {
	if limit < 1 || limit > PageLimit {
		return nil, refuse(causeInvalid, "Room list limit must be between 1 and %d.", PageLimit)
	}
	if offset < 0 {
		return nil, refuse(causeInvalid, "Room list offset cannot be negative.")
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

// Room returns a live room by ID, or a disbanded room with a retained log when disbanded is true.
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

// Claimed returns the latest authority.claimed event for the room's current epoch, or false if the room was never taken over.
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

// Hosted returns bindings for all active rooms hosted by this installation, sorted by room ID.
func (s *Store) Hosted(ctx context.Context) ([]Binding, error) {
	return s.bindings(ctx, `SELECT id, authority, epoch FROM rooms WHERE disbanded_at IS NULL AND authority = ? ORDER BY id`)
}

// Due returns bindings for active hosted rooms with pending work: unindexed events, active tasks, or unpublished task outcomes.
func (s *Store) Due(ctx context.Context) ([]Binding, error) {
	return s.bindings(ctx, `SELECT r.id, r.authority, r.epoch FROM rooms r WHERE r.disbanded_at IS NULL AND r.authority = ? AND (`+
		`r.next_seq - 1 > COALESCE((SELECT c.through_seq FROM cursors c WHERE c.room_id = r.id), 0) `+
		`OR EXISTS (SELECT 1 FROM tasks t WHERE t.room_id = r.id AND t.status IN ('queued', 'running', 'stopping', 'indeterminate')) `+
		`OR EXISTS (SELECT 1 FROM tasks t WHERE t.room_id = r.id AND t.status IN ('settled', 'failed', 'cancelled', 'deferred') `+
		`AND NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = t.room_id AND p.task_id = t.id AND (`+
		`(t.status = 'deferred' AND p.kind = 'turn.deferred' AND p.generation = t.generation) `+
		`OR (t.status != 'deferred' AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled')))))) ORDER BY r.updated_at, r.id`)
}

// bindings runs a query accepting s.self() and scans each row into a Binding.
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

// Rename updates a live room's name and appends a room.renamed event under event.
// Replaying the same event ID and name returns replayed=true, and conflicting IDs or stale bindings return ErrEventTaken or ErrAuthority.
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

// Disband permanently disbands a room, appends room.disbanded, clears member homes, and queues revocations for remaining remote links.
// Returns a replayed Tombstone if already disbanded, ErrAuthority on host/epoch mismatch, or ErrHeldGrants if unexpired held grants remain.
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
		// Queue revocations for any links added between link retirement and the disband transaction.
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

// Prune removes disbanded room logs that exceed Retention or maxDisbanded, keeping their IDs retired, and returns the pruned count.
func (s *Store) Prune(ctx context.Context) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		var err error
		gone, err = t.prune(ctx, true, -1)
		return err
	})
	return gone, err
}

// dependents lists tables with room rows in deletion order (rooms last, and work tables also cascade on delete).
var dependents = [][2]string{{"transcript", "room_id"}, {"publications", "room_id"}, {"watermarks", "room_id"}, {"active", "room_id"},
	{"threads", "room_id"}, {"cursors", "room_id"}, {"asks", "room_id"}, {"stalls", "room_id"}, {"sessions", "room_id"}, {"tasks", "room_id"},
	{"leases", "room_id"}, {"links", "room_id"}, {"receipts", "room_id"}, {"shares", "room_id"}, {"homes", "room_id"},
	{"attempt_homes", "room_id"}, {"router_claims", "room_id"}, {"work_sends", "room_id"}, {"work", "room_id"}, {"events", "room_id"},
	{"rooms", "id"}}

// prune deletes disbanded rooms exceeding Retention, maxDisbanded, or the byte budget (when non-negative), returning the removed count.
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
	// Remove transport bindings for sessions belonging to pruned rooms.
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

// bytes returns the total event bytes across all rooms.
func (t *tx) bytes(ctx context.Context) (int64, error) {
	var total int64
	err := t.QueryRowContext(ctx, `SELECT COALESCE(SUM(event_bytes), 0) FROM rooms`).Scan(&total)
	return total, err
}

// oldest returns disbanded room IDs, oldest first, covering at least excess combined event bytes.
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

// Reseat updates references to a renamed profile across all rooms and returns the number of updated rooms.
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
				// Preserve peer routing through the renamed local profile.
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

// Seating returns IDs of active rooms that reference the profile either directly or via a peer invitation.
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

// GrantDigest returns the SHA-256 hex digest used to store and log grant revocations without exposing the token.
func GrantDigest(grant string) string {
	sum := sha256.Sum256([]byte(grant))
	return hex.EncodeToString(sum[:])
}

// HardExpiry extracts the hard expiration timestamp (horizon, falling back to expires) from an unsigned grant token.
// Unparseable tokens default to now + owedHorizon.
func HardExpiry(grant string, now time.Time) time.Time {
	if ends, ok := grantEnd(grant); ok {
		return ends
	}
	return now.Add(owedHorizon)
}

// grantEnd parses the horizon (or expires) claim from a base64url "<claims>.<signature>" grant token.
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

// millis decodes a numeric Unix millisecond JSON field, returning false if missing, null, or non-numeric.
func millis(raw json.RawMessage) (int64, bool) {
	var value *float64
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value == nil {
		return 0, false
	}
	return int64(*value), true
}
