package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Local replica limits for rooms shared by other icebath instances.
const (
	// maxReplicas caps the total number of replicas stored concurrently.
	maxReplicas = 256
	// ReplicaDisbandedKept is the retention window for a replica after its home disbands the room.
	ReplicaDisbandedKept = 24 * time.Hour
	// refusedKept is the retention window for acknowledged outbox rejections.
	refusedKept = time.Hour
	// maxQueued caps pending outbox changes across all replicated homes.
	maxQueued = 1000
	// uncopiedKept is how long this icebath remembers why it removed a copied room.
	uncopiedKept = 30 * 24 * time.Hour
	// maxUncopied caps the removed copies this icebath remembers, dropping the oldest first.
	maxUncopied = 1024
)

// Reasons this icebath removed its copy of a room, stored in uncopied.cause.
const (
	// uncopiedUnshared means the host stopped sharing the room with this icebath.
	uncopiedUnshared = "unshared"
	// uncopiedDisbanded means the host disbanded the room and the copy outlived ReplicaDisbandedKept.
	uncopiedDisbanded = "disbanded"
)

// remember records why this icebath removes a room copy, before the copy goes, so a later read by room ID says why instead of not
// found. It drops the oldest records beyond maxUncopied.
func (t *tx) remember(ctx context.Context, room, cause string) error {
	if _, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO uncopied (room_id, name, label, cause, uncopied_at) SELECT room_id, name, `+
		`label, ?, ? FROM replicas WHERE room_id = ?`, cause, t.stamp(), room); err != nil {
		return err
	}
	_, err := t.ExecContext(ctx, `DELETE FROM uncopied WHERE room_id NOT IN (SELECT room_id FROM uncopied ORDER BY uncopied_at DESC, `+
		`room_id LIMIT ?)`, maxUncopied)
	return err
}

// uncopiedOf returns the refusal that says why this icebath removed the room copy, or ErrNoRoom without such a record.
func uncopiedOf(ctx context.Context, q sqlitex.Querier, room string) error {
	var name, label, cause string
	err := q.QueryRowContext(ctx, `SELECT name, label, cause FROM uncopied WHERE room_id = ?`, room).Scan(&name, &label, &cause)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNoRoom
	case err != nil:
		return err
	case cause == uncopiedDisbanded:
		return refuse(causeUncopied, "%s disbanded room %s, and this icebath removed its copy after keeping it for %s.", label, name,
			strs.Count(int(ReplicaDisbandedKept/time.Hour), "hour"))
	}
	return refuse(causeUncopied, "%s stopped sharing room %s with this icebath, so its copy here was removed.", label, name)
}

// Outbox operation kinds queued on a replica for its hosting icebath.
const (
	OpSend      = "send"
	OpRename    = "rename"
	OpStop      = "stop"
	OpContinue  = "continue"
	OpApprove   = "approve"
	OpRetry     = "retry"
	OpDiscard   = "discard"
	OpDisband   = "disband"
	OpFetch     = "fetch"
	OpConfigure = "configure"
	OpMembers   = "members"
)

// Decode parses and validates a JSON payload string for the given event kind.
func Decode(kind, raw string) (Payload, error) {
	payload, err := decode(kind, raw)
	if err != nil {
		var refusal *Refusal
		if !errors.As(err, &refusal) {
			return nil, refuse(causeInvalid, "Invalid %s event.", kind)
		}
		return nil, err
	}
	if err := payload.check(); err != nil {
		return nil, err
	}
	return payload, nil
}

// Pushed represents a replication sync batch sent by a room's hosting icebath.
type Pushed struct {
	Room, Name string
	Members    []Member
	// Authority is the hosting instance at Epoch, and Latest is its highest log seq.
	Authority string
	Epoch     int64
	Latest    int64
	// Events contains contiguous log entries following the replica's current tail.
	Events []Event
	// Home identifies the sharing source, Label is its display name, URL is its address, and Profile is the local peer profile.
	Home, Label, URL, Profile string
	// Status is the JSON-encoded room work status from the host (empty if disbanded).
	Status string
	// Work is the latest evidence record from the host, or nil if omitted.
	Work *Evidence
	// Disbanded records when the host disbanded the room, or zero if active.
	Disbanded time.Time
}

// Replica holds the local read-only copy of a room hosted on another icebath instance.
type Replica struct {
	// Room mirrors the replicated room state, with Latest set to the newest stored event seq.
	Room Room
	// Known is the highest seq reported by the hosting log.
	Known int64
	// Home identifies the sharing source, Label is its display name, URL is its address, and Profile is the local peer profile.
	Home, Label, URL, Profile string
	// Status is the last reported JSON-encoded room work status.
	Status string
	// Work is the last reported evidence record, or nil if none was sent.
	Work *Evidence
	// Synced records when the host last synced this replica.
	Synced time.Time
}

const replicaColumns = "room_id, name, members, authority, epoch, last_seq, latest_seq, event_bytes, home, label, url, profile, status, " +
	"work, disbanded_at, synced_at, created_at, updated_at"

// scanReplica reads one Replica row from a SQL row scanner.
func scanReplica(row scanner) (Replica, error) {
	var copied Replica
	var members, work string
	var disbanded sql.NullInt64
	var synced, created, updated int64
	if err := row.Scan(&copied.Room.ID, &copied.Room.Name, &members, &copied.Room.Authority, &copied.Room.Epoch, &copied.Room.Latest,
		&copied.Known, &copied.Room.Bytes, &copied.Home, &copied.Label, &copied.URL, &copied.Profile, &copied.Status, &work, &disbanded,
		&synced, &created, &updated); err != nil {
		return Replica{}, err
	}
	if err := json.Unmarshal([]byte(members), &copied.Room.Members); err != nil {
		return Replica{}, err
	}
	if work != "" {
		copied.Work = &Evidence{}
		if err := json.Unmarshal([]byte(work), copied.Work); err != nil {
			return Replica{}, err
		}
	}
	copied.Room.Revision = copied.Room.Latest
	copied.Room.Disbanded, copied.Synced = moment(disbanded), time.UnixMilli(synced)
	copied.Room.Created, copied.Room.Updated = time.UnixMilli(created), time.UnixMilli(updated)
	return copied, nil
}

// Ingest applies a replication batch for a remote room, persisting events up to the first validation failure and returning the highest stored seq.
func (s *Store) Ingest(ctx context.Context, pushed Pushed) (int64, error) {
	id, err := ident(pushed.Room, "room id")
	if err != nil {
		return 0, err
	}
	name, err := named(pushed.Name)
	if err != nil {
		return 0, err
	}
	_, members, err := seated(pushed.Members)
	if err != nil {
		return 0, err
	}
	for _, field := range [][2]string{{pushed.Authority, "host icebath"}, {pushed.Home, "share source icebath"},
		{pushed.Profile, "share target profile"}} {
		if err := exact(field[0], field[1]); err != nil {
			return 0, err
		}
	}
	if pushed.Epoch < 1 || pushed.Latest < 0 {
		return 0, refuse(causeInvalid, "A shared room requires an epoch starting at 1 and a non-negative latest event seq.")
	}
	var work string
	if pushed.Work != nil {
		if err := pushed.Work.check(id); err != nil {
			return 0, err
		}
		encoded, err := json.Marshal(pushed.Work)
		if err != nil {
			return 0, err
		}
		work = string(encoded)
	}
	label := strs.Clip(strs.Filled(pushed.Label, pushed.Home), MaxName)
	var stored int64
	var refused error
	err = s.write(ctx, func(t *tx) error {
		stored, refused = 0, nil
		if own, ok, err := roomOf(ctx, t, id); err != nil {
			return err
		} else if ok && own.Authority == s.self() {
			return refuse(causeRegression, "This icebath hosts room %s at epoch %d.", id, own.Epoch)
		} else if ok {
			// A room this icebath hosted before another host took it over becomes the replica in this same transaction, so no reader
			// sees the room missing between the two.
			if err := t.shed(ctx, id); err != nil {
				return err
			}
		}
		copied, err := scanReplica(t.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ?`, id))
		fresh := errors.Is(err, sql.ErrNoRows)
		switch {
		case err != nil && !fresh:
			return err
		case fresh:
			var count int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM replicas`).Scan(&count); err != nil {
				return err
			}
			if count >= maxReplicas {
				return refuse(causeFull, "This icebath can store copies of at most %d remote rooms.", maxReplicas)
			}
			// Sharing a room again clears its removal record.
			if _, err := t.ExecContext(ctx, `DELETE FROM uncopied WHERE room_id = ?`, id); err != nil {
				return err
			}
		case copied.Home != pushed.Home:
			return refuse(causeRoomTaken, "Room %s is already replicated from another host.", id)
		case pushed.Epoch < copied.Room.Epoch:
			return refuse(causeRegression, "Room %s is replicated at epoch %d, which is newer than %d.", id, copied.Room.Epoch, pushed.Epoch)
		}
		size := copied.Room.Bytes
		before, err := t.copyEnd(ctx, id, copied.Room.Latest)
		if err != nil {
			return err
		}
		held, err := t.copiedIDs(ctx, id, before.seq, pushed.Events)
		if err != nil {
			return err
		}
		for _, event := range pushed.Events {
			if event.Seq <= before.seq {
				continue
			}
			kept, err := copyable(id, pushed, event, before, size, held)
			if err != nil {
				refused = err
				break
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES `+
				`(?, ?, ?, ?, ?, ?, ?, ?)`, id, event.Seq, event.ID, kept.kind, string(kept.actor), event.Epoch, string(kept.payload),
				event.At.UnixMilli()); err != nil {
				return err
			}
			held[event.ID] = true
			before = copyTail{seq: event.Seq, epoch: event.Epoch, kind: kept.kind, known: true}
			size += kept.size
		}
		last := before.seq
		now := t.stamp()
		var disbanded any
		if !pushed.Disbanded.IsZero() {
			disbanded = pushed.Disbanded.UnixMilli()
		}
		if fresh {
			_, err = t.ExecContext(ctx, `INSERT INTO replicas (`+replicaColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				id, name, members, pushed.Authority, pushed.Epoch, last, max(pushed.Latest, last), size, pushed.Home, label, pushed.URL,
				pushed.Profile, pushed.Status, work, disbanded, now, now, now)
		} else {
			if work == "" {
				work = func() string {
					if copied.Work == nil {
						return ""
					}
					encoded, _ := json.Marshal(copied.Work)
					return string(encoded)
				}()
			}
			_, err = t.ExecContext(ctx, `UPDATE replicas SET name = ?, members = ?, authority = ?, epoch = ?, last_seq = ?, latest_seq = ?, `+
				`event_bytes = ?, label = ?, url = ?, profile = ?, status = ?, work = ?, disbanded_at = ?, synced_at = ?, updated_at = ? `+
				`WHERE room_id = ?`, name, members, pushed.Authority, pushed.Epoch, last, max(pushed.Latest, last), size, label, pushed.URL,
				pushed.Profile, pushed.Status, work, disbanded, now, now, id)
		}
		stored = last
		return err
	})
	if err != nil {
		return 0, err
	}
	return stored, refused
}

// copyTail summarizes the last stored event in a replica (known is false when the replica is empty or the tail row is missing).
type copyTail struct {
	seq, epoch int64
	kind       string
	known      bool
}

// copyEnd fetches the tail event metadata at seq for a replica.
func (t *tx) copyEnd(ctx context.Context, room string, seq int64) (copyTail, error) {
	end := copyTail{seq: seq}
	if seq < 1 {
		return end, nil
	}
	err := t.QueryRowContext(ctx, `SELECT kind, epoch FROM replica_events WHERE room_id = ? AND seq = ?`, room, seq).Scan(&end.kind,
		&end.epoch)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return end, nil
	case err != nil:
		return copyTail{}, err
	}
	end.known = true
	return end, nil
}

// copiedIDs returns the subset of incoming event IDs after the given seq that already exist in the replica.
func (t *tx) copiedIDs(ctx context.Context, room string, after int64, sent []Event) (map[string]bool, error) {
	held := map[string]bool{}
	args := []any{room}
	for _, event := range sent {
		if event.Seq > after {
			args = append(args, event.ID)
		}
	}
	if len(args) == 1 {
		return held, nil
	}
	ids, err := texts(ctx, t, `SELECT id FROM replica_events WHERE room_id = ? AND id IN (`+marks(len(args)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		held[id] = true
	}
	return held, nil
}

// copyRow holds the serialized columns and byte size for a validated replica event.
type copyRow struct {
	kind           string
	actor, payload []byte
	size           int64
}

// copyable validates an incoming replicated event against sequence continuity, actor permissions, epoch transitions, and storage quotas.
func copyable(room string, pushed Pushed, event Event, before copyTail, size int64, held map[string]bool) (copyRow, error) {
	if event.Seq != before.seq+1 {
		return copyRow{}, refuse(causeGap, "Events sent for room %s start at %d, but this replica stops at %d.", room, event.Seq,
			before.seq)
	}
	if event.Room != "" && event.Room != room {
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s belongs to room %s.", event.Seq, room, event.Room)
	}
	if event.Payload == nil {
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s has no payload.", event.Seq, room)
	}
	if err := exact(event.ID, "event id"); err != nil {
		return copyRow{}, err
	}
	if held[event.ID] {
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s duplicates event ID %s already in the replica.",
			event.Seq, room, event.ID)
	}
	who, err := json.Marshal(event.Actor)
	if err != nil {
		return copyRow{}, err
	}
	what, err := json.Marshal(event.Payload)
	if err != nil {
		return copyRow{}, err
	}
	if len(who) > maxActorBytes || len(what) > MaxEventBytes {
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s exceeds the room event size limit.", event.Seq, room)
	}
	kind := event.Payload.Kind()
	payload, err := Decode(kind, string(what))
	if err != nil {
		return copyRow{}, refuse(causeInvalid, "Invalid event %d sent for room %s: %s", event.Seq, room, err.Error())
	}
	if err := copiedAuthor(room, pushed, event, payload); err != nil {
		return copyRow{}, err
	}
	switch {
	case kind == KindLoss:
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s records authority loss, which a host never replicates.",
			event.Seq, room)
	case before.kind == KindDisbanding:
		return copyRow{}, refuse(causeInvalid, "Room %s was disbanded at event %d, so event %d cannot follow.", room, before.seq,
			event.Seq)
	case (event.Seq == 1) != (kind == KindCreation):
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s is invalid: a room log must start with a single creation event.",
			event.Seq, room)
	case event.Epoch < 1 || event.Epoch > pushed.Epoch:
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s has epoch %d, outside 1..%d.",
			event.Seq, room, event.Epoch, pushed.Epoch)
	case event.Seq == 1 && event.Epoch != 1:
		return copyRow{}, refuse(causeInvalid, "Room %s must be created at epoch 1, not epoch %d.", room,
			event.Epoch)
	}
	if claim, ok := payload.(Claim); ok {
		switch {
		case claim.Epoch != event.Epoch || before.known && event.Epoch != before.epoch+1:
			return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s claims authority at a non-consecutive epoch.", event.Seq, room)
		case claim.Epoch == pushed.Epoch && claim.Authority != pushed.Authority:
			return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s claims authority for %s, but %s hosts the room at epoch %d.",
				event.Seq, room, claim.Authority, pushed.Authority, pushed.Epoch)
		}
	} else if before.known && event.Epoch != before.epoch {
		return copyRow{}, refuse(causeInvalid, "Event %d sent for room %s has epoch %d instead of %d; only an authority claim starts a new epoch.",
			event.Seq, room, event.Epoch, before.epoch)
	}
	grown := int64(len(event.ID) + len(kind) + len(who) + len(what))
	if kind != KindDisbanding {
		events, bytes := int64(MaxEvents), int64(maxRoomBytes)
		if authorKind(kind) == ActorHost || kind == KindClaim {
			events, bytes = events+reserveEvents, bytes+reserveBytes
		}
		if event.Seq > events || size+grown > bytes {
			return copyRow{}, refuse(causeFull, "Replica for room %s cannot accept more events.", room)
		}
	}
	return copyRow{kind: kind, actor: who, payload: what, size: grown}, nil
}

// copiedAuthor validates the event actor against the event kind and room host.
func copiedAuthor(room string, pushed Pushed, event Event, payload Payload) error {
	actor, kind := event.Actor, payload.Kind()
	writer := authorKind(kind)
	if actor.Kind != writer {
		return refuse(causeInvalid, "A %s event requires actor kind %s; event %d sent for room %s is invalid.", kind, writer,
			event.Seq, room)
	}
	if err := exact(actor.ID, "event author id"); err != nil {
		return err
	}
	switch writer {
	case ActorSystem:
		itself := system()
		if kind == KindClaim || kind == KindLoss {
			itself = handover()
		}
		if actor != itself {
			return refuse(causeInvalid, "System event %d sent for room %s has an invalid actor.",
				event.Seq, room)
		}
	case ActorHost:
		if actor.Name != "" || actor.Profile != "" {
			return refuse(causeInvalid, "Host event %d sent for room %s cannot specify a display name or profile.", event.Seq, room)
		}
		if event.Epoch == pushed.Epoch && actor.ID != pushed.Authority {
			return refuse(causeInvalid, "Host event %d sent for room %s is authored by %s, but %s hosts the room at epoch %d.",
				event.Seq, room, actor.ID, pushed.Authority, pushed.Epoch)
		}
	default:
		if actor.Name != jsonx.PyStrip(actor.Name) || utf8.RuneCountInString(actor.Name) > MaxName {
			return refuse(causeInvalid, "Author names cannot exceed %d characters or have leading or trailing spaces; event %d sent for room %s is invalid.",
				MaxName, event.Seq, room)
		}
		if actor.Profile != "" {
			if err := profiled(actor.Profile); err != nil {
				return err
			}
		}
		if reply, ok := payload.(Reply); ok && actor.ID != reply.Member {
			return refuse(causeInvalid, "A reply must be authored by its assigned member; event %d sent for room %s is invalid.",
				event.Seq, room)
		}
	}
	return nil
}

// Replica returns the local replica for room, returning ErrNoRoom if missing or disbanded unless disbanded is true, and the reason as an
// ErrUncopied refusal for a copy this icebath removed.
func (s *Store) Replica(ctx context.Context, room string, disbanded bool) (Replica, error) {
	var copied Replica
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		copied, err = scanReplica(q.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ? AND (disbanded_at IS `+
			`NULL OR ?)`, room, flag(disbanded)))
		if errors.Is(err, sql.ErrNoRows) {
			return uncopiedOf(ctx, q, room)
		}
		return err
	})
	return copied, err
}

// Replicas returns all local replicas ordered by most recently updated, optionally including disbanded rooms.
func (s *Store) Replicas(ctx context.Context, disbanded bool) ([]Replica, error) {
	var out []Replica
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE disbanded_at IS NULL OR ? ORDER BY updated_at DESC, `+
			`room_id`, flag(disbanded))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			copied, err := scanReplica(rows)
			if err != nil {
				return err
			}
			out = append(out, copied)
		}
		return rows.Err()
	})
	return out, err
}

// ReplicaEvents reads replicated events after the given seq up to limit events within the read byte budget. If a single oversized event blocks progress, it returns an explicit refusal naming the seq to skip.
func (s *Store) ReplicaEvents(ctx context.Context, room string, after int64, limit int) (Page, error) {
	if limit < 1 || limit > PageLimit {
		return Page{}, refuse(causeInvalid, "A log read limit must be between 1 and %d events.", PageLimit)
	}
	var page Page
	err := s.read(ctx, func(q sqlitex.Querier) error {
		copied, err := scanReplica(q.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ?`, room))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoRoom
		}
		if err != nil {
			return err
		}
		if after < 0 || after > copied.Room.Latest {
			return refuse(causeInvalid, "Replica ends at event %d, before the requested cursor.", copied.Room.Latest)
		}
		page = Page{Cursor: after, Latest: copied.Room.Latest, Authority: copied.Room.Authority, Epoch: copied.Room.Epoch}
		page.Events, err = events(ctx, q, `WITH page AS (SELECT room_id, seq, id, kind, actor, epoch, payload, created_at, SUM(LENGTH(CAST(id `+
			`AS BLOB)) + LENGTH(CAST(kind AS BLOB)) + LENGTH(CAST(actor AS BLOB)) + LENGTH(CAST(payload AS BLOB))) OVER (ORDER BY seq) AS bytes `+
			`FROM replica_events WHERE room_id = ? AND seq > ? ORDER BY seq LIMIT ?) SELECT room_id, seq, id, kind, actor, epoch, payload, `+
			`created_at FROM page WHERE bytes <= ? ORDER BY seq`, room, after, limit, pageBytes)
		if err != nil {
			return err
		}
		if n := len(page.Events); n > 0 {
			page.Cursor = page.Events[n-1].Seq
		}
		page.More = page.Cursor < page.Latest
		if len(page.Events) > 0 || !page.More {
			return nil
		}
		var next int64
		if err := q.QueryRowContext(ctx, `SELECT COALESCE(MIN(seq), 0) FROM replica_events WHERE room_id = ? AND seq > ?`, room,
			after).Scan(&next); err != nil {
			return err
		}
		if next == 0 {
			return refuse(causeInvalid, "Replica of room %s is missing events after event %d.", copied.Room.Name, after)
		}
		return refuse(causeInvalid, "Event %d in replica of room %s is too large to read; resume after seq %d to skip it.", next, copied.Room.Name, next)
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// DropReplica deletes the replica and associated rows if it belongs to home, returning false otherwise.
func (s *Store) DropReplica(ctx context.Context, room, home string) (bool, error) {
	var dropped bool
	err := s.write(ctx, func(t *tx) error {
		var stored string
		err := t.QueryRowContext(ctx, `SELECT home FROM replicas WHERE room_id = ?`, room).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) || err == nil && stored != home {
			dropped = false
			return nil
		}
		if err != nil {
			return err
		}
		dropped = true
		if err := t.remember(ctx, room, uncopiedUnshared); err != nil {
			return err
		}
		return t.uncopy(ctx, room)
	})
	return dropped, err
}

// shed removes the local hosted-room rows for a room taken over by another host, within the open transaction that re-creates its ID as
// a replica. Work records from prior epochs stay linked via cascade.
func (t *tx) shed(ctx context.Context, room string) error {
	if err := t.forsake(ctx, room); err != nil {
		return err
	}
	// Remove session transport bindings alongside the room's sessions.
	if _, err := t.ExecContext(ctx, `DELETE FROM transports WHERE session IN (SELECT session FROM sessions WHERE room_id = ?)`,
		room); err != nil {
		return err
	}
	for _, table := range dependents {
		if table[0] == "work" || table[0] == "work_sends" {
			continue
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM `+table[0]+` WHERE `+table[1]+` = ?`, room); err != nil {
			return err
		}
	}
	return nil
}

// uncopy deletes a replica and all associated rows within an open transaction.
func (t *tx) uncopy(ctx context.Context, room string) error {
	for _, table := range []string{"replica_events", "replica_files", "replica_uploads", "outbox", "replicas"} {
		if _, err := t.ExecContext(ctx, `DELETE FROM `+table+` WHERE room_id = ?`, room); err != nil {
			return err
		}
	}
	return nil
}

// PruneReplicas removes disbanded replicas older than ReplicaDisbandedKept, remembering why for uncopiedKept, and expired outbox
// rejections and removal records, returning the count of replicas removed.
func (s *Store) PruneReplicas(ctx context.Context) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		gone = 0
		stale, err := texts(ctx, t, `SELECT room_id FROM replicas WHERE disbanded_at IS NOT NULL AND disbanded_at <= ?`,
			t.now.Add(-ReplicaDisbandedKept).UnixMilli())
		if err != nil {
			return err
		}
		for _, room := range stale {
			if err := t.remember(ctx, room, uncopiedDisbanded); err != nil {
				return err
			}
			if err := t.uncopy(ctx, room); err != nil {
				return err
			}
		}
		gone = len(stale)
		if _, err := t.ExecContext(ctx, `DELETE FROM uncopied WHERE uncopied_at <= ?`, t.now.Add(-uncopiedKept).UnixMilli()); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM outbox WHERE acked = 1 AND created_at <= ?`, t.now.Add(-refusedKept).UnixMilli())
		return err
	})
	return gone, err
}

// Op represents a queued user mutation on a replica awaiting delivery to the hosting icebath.
type Op struct {
	ID, Room, Op string
	// Params is the JSON-encoded operation payload.
	Params json.RawMessage
	// Queued is the creation timestamp, Acked reports host acknowledgment, and Error records any host rejection.
	Queued time.Time
	Acked  bool
	Error  string
}

// Queue appends a pending operation to the replica outbox for delivery on the next sync and returns the operation ID.
func (s *Store) Queue(ctx context.Context, room, op string, params any) (string, error) {
	encoded, err := json.Marshal(params)
	if err != nil {
		return "", err
	}
	id := "op_" + strs.Random(16)
	err = s.write(ctx, func(t *tx) error {
		var live bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM replicas WHERE room_id = ? AND disbanded_at IS NULL)`, room).
			Scan(&live); err != nil {
			return err
		}
		if !live {
			return ErrNoRoom
		}
		var queued int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox WHERE acked = 0`).Scan(&queued); err != nil {
			return err
		}
		if queued >= maxQueued {
			return refuse(causeFull, "Already reached %d queued changes for room hosts. Wait for sync before queuing more.", maxQueued)
		}
		_, err := t.ExecContext(ctx, `INSERT INTO outbox (id, ordinal, room_id, op, params, created_at) VALUES (?, (SELECT COALESCE(MAX(`+
			`ordinal), 0) + 1 FROM outbox), ?, ?, ?, ?)`, id, room, op, string(encoded), t.stamp())
		return err
	})
	return id, err
}

// Queued returns pending unacknowledged outbox operations for home ordered oldest first.
func (s *Store) Queued(ctx context.Context, home string) ([]Op, error) {
	return s.ops(ctx, `SELECT o.id, o.room_id, o.op, o.params, o.created_at, o.acked, o.error FROM outbox o JOIN replicas r ON `+
		`r.room_id = o.room_id WHERE r.home = ? AND o.acked = 0 ORDER BY o.ordinal`, home)
}

// Outbox returns all outbox operations for room (both pending and acknowledged errors), ordered oldest first.
func (s *Store) Outbox(ctx context.Context, room string) ([]Op, error) {
	return s.ops(ctx, `SELECT id, room_id, op, params, created_at, acked, error FROM outbox WHERE room_id = ? ORDER BY ordinal`, room)
}

// ops scans Op rows returned by query.
func (s *Store) ops(ctx context.Context, query string, args ...any) ([]Op, error) {
	var out []Op
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var op Op
			var params string
			var queued int64
			var acked int
			if err := rows.Scan(&op.ID, &op.Room, &op.Op, &params, &queued, &acked, &op.Error); err != nil {
				return err
			}
			op.Params, op.Queued, op.Acked = json.RawMessage(params), time.UnixMilli(queued), acked == 1
			out = append(out, op)
		}
		return rows.Err()
	})
	return out, err
}

// Answered records the host's response to a queued operation, deleting accepted operations and marking rejected operations.
func (s *Store) Answered(ctx context.Context, home, id, refused string) error {
	return s.write(ctx, func(t *tx) error {
		if refused == "" {
			_, err := t.ExecContext(ctx, `DELETE FROM outbox WHERE id = ? AND room_id IN (SELECT room_id FROM replicas WHERE home = ?)`, id, home)
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE outbox SET acked = 1, error = ? WHERE id = ? AND room_id IN (SELECT room_id FROM replicas WHERE `+
			`home = ?)`, refused, id, home)
		return err
	})
}

// ClearOutbox removes all queued outbox operations for a replica (typically on local promotion).
func (s *Store) ClearOutbox(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM outbox WHERE room_id = ?`, room)
		return err
	})
}

// Uploaded holds a staged replica file upload along with its raw bytes and digest.
type Uploaded struct {
	File
	Room, Upload, SHA256 string
	Data                 []byte
}

// KeepUpload stores a user-uploaded file for a pending replica message, idempotently returning any existing file for the same upload ID.
func (s *Store) KeepUpload(ctx context.Context, upload Upload) (File, error) {
	if err := exact(upload.ID, "upload id"); err != nil {
		return File{}, err
	}
	if len(upload.Data) == 0 || len(upload.Data) > MaxFileBytes {
		return File{}, refuse(causeFile, "A room file must be between 1 and %d bytes.", MaxFileBytes)
	}
	sum := sha256.Sum256([]byte(upload.Room + "\x00" + upload.ID))
	name := bareName(upload.Name)
	kind, mime := classify(name, upload.Mime, upload.Data)
	digest := sha256.Sum256(upload.Data)
	file := File{ID: "att_" + hex.EncodeToString(sum[:16]), Kind: kind, Name: name, Size: int64(len(upload.Data)), Mime: mime}
	if err := file.Check(); err != nil {
		return File{}, err
	}
	var stored File
	err := s.write(ctx, func(t *tx) error {
		var live bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM replicas WHERE room_id = ? AND disbanded_at IS NULL)`, upload.Room).
			Scan(&live); err != nil {
			return err
		}
		if !live {
			return ErrNoRoom
		}
		var count int64
		var bytes int64
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM replica_uploads WHERE room_id = ?`, upload.Room).
			Scan(&count, &bytes); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO replica_uploads (room_id, file_id, upload_id, kind, name, mime, size, sha256, `+
			`data, created_at) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE ? < ? AND ? <= ?`, upload.Room, file.ID, upload.ID, file.Kind,
			file.Name, file.Mime, file.Size, hex.EncodeToString(digest[:]), upload.Data, t.stamp(), count, MaxUploads,
			bytes+file.Size, MaxUploadBytes); err != nil {
			return err
		}
		err := t.QueryRowContext(ctx, `SELECT file_id, kind, name, size, mime FROM replica_uploads WHERE room_id = ? AND file_id = ?`,
			upload.Room, file.ID).Scan(&stored.ID, &stored.Kind, &stored.Name, &stored.Size, &stored.Mime)
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeQuota, "Pending uploads in a room are limited to %s and %s. Send them first, or withdraw some with "+
				"/rooms withdraw %s <upload>.", strs.Size(MaxUploadBytes), strs.Count(MaxUploads, "file"), upload.Room)
		}
		return err
	})
	return stored, err
}

// Uploads retrieves staged uploads for the requested file IDs, returning ErrNoFile if any ID is missing.
func (s *Store) Uploads(ctx context.Context, room string, ids []string) ([]Uploaded, error) {
	var out []Uploaded
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		for _, id := range ids {
			var upload Uploaded
			err := q.QueryRowContext(ctx, `SELECT file_id, kind, name, size, mime, upload_id, sha256, data FROM replica_uploads WHERE `+
				`room_id = ? AND file_id = ?`, room, id).Scan(&upload.ID, &upload.Kind, &upload.Name, &upload.Size, &upload.Mime,
				&upload.Upload, &upload.SHA256, &upload.Data)
			if errors.Is(err, sql.ErrNoRows) {
				return refuse(causeNoFile, "One of the referenced files has not been uploaded to this room.")
			}
			if err != nil {
				return err
			}
			upload.Room = room
			out = append(out, upload)
		}
		return nil
	})
	return out, err
}

// Taken deletes staged uploads after the host accepts the queued message.
func (s *Store) Taken(ctx context.Context, room string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.write(ctx, func(t *tx) error {
		args := []any{room}
		for _, id := range ids {
			args = append(args, id)
		}
		_, err := t.ExecContext(ctx, `DELETE FROM replica_uploads WHERE room_id = ? AND file_id IN (`+marks(len(ids))+`)`, args...)
		return err
	})
}

// Fetched returns a fully downloaded replica file by ID, returning false if the file is incomplete or missing.
func (s *Store) Fetched(ctx context.Context, room, file string) (File, []byte, bool, error) {
	var found File
	var data []byte
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var digest string
		err := q.QueryRowContext(ctx, `SELECT file_id, kind, name, size, mime, sha256, data FROM replica_files WHERE room_id = ? AND `+
			`file_id = ? ORDER BY created_at DESC LIMIT 1`, room, file).Scan(&found.ID, &found.Kind, &found.Name, &found.Size, &found.Mime,
			&digest, &data)
		if errors.Is(err, sql.ErrNoRows) {
			ok = false
			return nil
		}
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		ok = int64(len(data)) == found.Size && hex.EncodeToString(sum[:]) == digest
		return nil
	})
	return found, data, ok, err
}

// Chunk is a byte slice of a replicated room file sent by the host starting at Offset.
type Chunk struct {
	Room, Event string
	File        File
	SHA256      string
	Offset      int64
	Data        []byte
}

// TakeChunk appends a file chunk from home in offset order, discarding and resetting any partial file that overflows or fails digest verification.
func (s *Store) TakeChunk(ctx context.Context, home string, chunk Chunk) error {
	if chunk.File.Size <= 0 || chunk.File.Size > MaxFileBytes || len(chunk.Data) == 0 {
		return nil
	}
	return s.write(ctx, func(t *tx) error {
		var stored string
		err := t.QueryRowContext(ctx, `SELECT home FROM replicas WHERE room_id = ?`, chunk.Room).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) || err == nil && stored != home {
			return nil
		}
		if err != nil {
			return err
		}
		var have []byte
		err = t.QueryRowContext(ctx, `SELECT data FROM replica_files WHERE room_id = ? AND event_id = ? AND file_id = ?`, chunk.Room,
			chunk.Event, chunk.File.ID).Scan(&have)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if chunk.Offset != int64(len(have)) {
			return nil
		}
		whole := append(append([]byte{}, have...), chunk.Data...)
		if int64(len(whole)) > chunk.File.Size {
			_, err := t.ExecContext(ctx, `DELETE FROM replica_files WHERE room_id = ? AND event_id = ? AND file_id = ?`, chunk.Room,
				chunk.Event, chunk.File.ID)
			return err
		}
		if int64(len(whole)) == chunk.File.Size {
			if sum := sha256.Sum256(whole); hex.EncodeToString(sum[:]) != chunk.SHA256 {
				_, err := t.ExecContext(ctx, `DELETE FROM replica_files WHERE room_id = ? AND event_id = ? AND file_id = ?`, chunk.Room,
					chunk.Event, chunk.File.ID)
				return err
			}
		}
		_, err = t.ExecContext(ctx, `INSERT INTO replica_files (room_id, event_id, file_id, kind, name, mime, size, sha256, data, created_at) `+
			`VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (room_id, event_id, file_id) DO UPDATE SET data = excluded.data`, chunk.Room,
			chunk.Event, chunk.File.ID, chunk.File.Kind, chunk.File.Name, chunk.File.Mime, chunk.File.Size, chunk.SHA256, whole, t.stamp())
		return err
	})
}

// Promote converts a local replica into a hosted room at epoch+1, re-seating local and home members, importing events and historical work evidence, assigning owner if unset, and removing replica state.
func (s *Store) Promote(ctx context.Context, room, reason, owner string) (Room, error) {
	reason = strs.Clip(strs.Line(reason), MaxName)
	if owner != "" {
		if err := checkOwner(owner); err != nil {
			return Room{}, err
		}
	}
	var promoted Room
	err := s.write(ctx, func(t *tx) error {
		promoted = Room{}
		self := s.self()
		copied, err := scanReplica(t.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ?`, room))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoRoom, "No replica found for remote room %s.", room)
		}
		if err != nil {
			return err
		}
		switch {
		case !copied.Room.Disbanded.IsZero():
			return refuse(causeNoRoom, "Room %s was disbanded at its home and cannot be promoted here.", room)
		case copied.Room.Authority == self:
			return refuse(causeTransition, "This icebath already hosts room %s.", room)
		}
		if _, ok, err := roomOf(ctx, t, room); err != nil {
			return err
		} else if ok {
			return refuse(causeRoomTaken, "Room %s already exists locally.", room)
		}
		if gone, err := retired(ctx, t, room); err != nil {
			return err
		} else if gone {
			return refuse(causeRoomTaken, "Room %s was previously disbanded here and cannot be reused.", room)
		}
		members := make([]Member, len(copied.Room.Members))
		for i, member := range copied.Room.Members {
			switch {
			case member.Peer != nil && member.Peer.Installation == self:
				member.Profile, member.Peer = member.Peer.Profile, nil
			case member.Peer == nil:
				address := ""
				if copied.URL != "" {
					address = copied.URL + "/p/" + member.Profile
				}
				member.Peer, member.Profile = &Peer{Installation: copied.Room.Authority, Profile: member.Profile, URL: address}, ""
			default:
				member.Peer = &Peer{Installation: member.Peer.Installation, Profile: member.Peer.Profile, URL: member.Peer.URL}
			}
			members[i] = member
		}
		_, encoded, err := seated(members)
		if err != nil {
			return err
		}
		epoch, now := copied.Room.Epoch+1, t.stamp()
		if _, err := t.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, epoch, next_seq, event_bytes, revision, created_at, `+
			`updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`, room, copied.Room.Name, encoded, self, epoch, copied.Room.Latest+1,
			copied.Room.Bytes, copied.Room.Created.UnixMilli(), now); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM router_claims WHERE room_id = ?`, room); err != nil {
			return err
		}
		copiedEvents, err := events(ctx, t, `SELECT room_id, seq, id, kind, actor, epoch, payload, created_at FROM replica_events WHERE `+
			`room_id = ? ORDER BY seq`, room)
		if err != nil {
			return err
		}
		for _, event := range copiedEvents {
			who, err := json.Marshal(event.Actor)
			if err != nil {
				return err
			}
			what, err := json.Marshal(event.Payload)
			if err != nil {
				return err
			}
			thread, discussion, task := event.Payload.of()
			if _, err := t.ExecContext(ctx, `INSERT INTO events (room_id, seq, id, kind, actor, epoch, payload, thread, discussion, task, `+
				`created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, room, event.Seq, event.ID, event.Kind(), string(who), event.Epoch,
				string(what), thread, discussion, task, event.At.UnixMilli()); err != nil {
				return err
			}
		}
		if copied.Work != nil {
			if err := t.keepEvidence(ctx, *copied.Work); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE work SET disposition = 'historical' WHERE room_id = ? AND disposition = 'current' AND `+
				`(authority != ? OR epoch != ?)`, room, self, epoch); err != nil {
				return err
			}
		}
		if owner != "" {
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO owners (room_id, owner) VALUES (?, ?)`, room, owner); err != nil {
				return err
			}
		}
		found, _, err := roomOf(ctx, t, room)
		if err != nil {
			return err
		}
		if _, err := t.put(ctx, found, claimID(epoch), handover(), Claim{Previous: copied.Room.Authority, Authority: self, Epoch: epoch,
			Promoted: true, Reason: reason}, marginReserve); err != nil {
			return err
		}
		for _, table := range []string{"replica_events", "replica_files", "replica_uploads", "replicas", "uncopied"} {
			if _, err := t.ExecContext(ctx, `DELETE FROM `+table+` WHERE room_id = ?`, room); err != nil {
				return err
			}
		}
		if promoted, _, err = roomOf(ctx, t, room); err != nil {
			return err
		}
		return t.capture(ctx, room)
	})
	return promoted, err
}

// claimID returns the system event ID for claiming room authority at epoch.
func claimID(epoch int64) string {
	return "system:authority-claimed:" + strconv.FormatInt(epoch, 10)
}

// lossID returns the system event ID for yielding room authority at epoch.
func lossID(epoch int64) string {
	return "system:authority-lost:" + strconv.FormatInt(epoch, 10)
}

// Demote transfers hosting authority for a local room to another icebath at a later epoch, appending a loss event and clearing shares. It is idempotent for the same authority and epoch, and returns ErrRegression if epoch is not newer.
func (s *Store) Demote(ctx context.Context, room, authority string, epoch int64) (Room, error) {
	if err := exact(authority, "host icebath"); err != nil {
		return Room{}, err
	}
	var demoted Room
	err := s.write(ctx, func(t *tx) error {
		found, ok, err := roomOf(ctx, t, room)
		switch {
		case err != nil:
			return err
		case !ok || !found.Live():
			return ErrNoRoom
		case found.Authority == authority && found.Epoch == epoch:
			demoted = found
			return nil
		case epoch <= found.Epoch:
			return refuse(causeRegression, "Room %s is at epoch %d, which is not earlier than %d.", room, found.Epoch, epoch)
		case found.Authority != s.self():
			return refuse(causeAuthority, "This icebath does not host room %s.", room)
		}
		next := found
		next.Epoch = epoch
		if _, err := t.put(ctx, next, lossID(epoch), handover(), Loss{Previous: found.Authority, Authority: authority, Epoch: epoch},
			marginLast); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE rooms SET authority = ?, epoch = ?, revision = revision + 1, updated_at = ? WHERE id = ?`,
			authority, epoch, t.stamp(), room); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM shares WHERE room_id = ?`, room); err != nil {
			return err
		}
		demoted, _, err = roomOf(ctx, t, room)
		return err
	})
	return demoted, err
}
