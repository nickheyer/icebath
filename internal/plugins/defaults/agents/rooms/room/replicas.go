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

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Local copies of rooms that other icebaths share with this one stay within these limits
const (
	// maxReplicas caps the copies kept at once
	maxReplicas = 256
	// ReplicaDisbandedKept is how long a copy stays readable after its home disbanded the room
	ReplicaDisbandedKept = 24 * time.Hour
	// refusedKept is how long a queued change that the home refused stays listed
	refusedKept = time.Hour
	// maxQueued caps the changes queued for every copy home at once
	maxQueued = 1000
)

// The change kinds that a user here queues on a copy for the icebath that hosts the room
const (
	OpSend     = "send"
	OpRename   = "rename"
	OpStop     = "stop"
	OpContinue = "continue"
	OpApprove  = "approve"
	OpRetry    = "retry"
	OpDiscard  = "discard"
	OpDisband  = "disband"
	OpFetch    = "fetch"
)

// Decode parses payload text into the payload type for the event kind, and refuses a malformed payload
func Decode(kind, raw string) (Payload, error) {
	payload, err := decode(kind, raw)
	if err != nil {
		var refusal *Refusal
		if !errors.As(err, &refusal) {
			return nil, refuse(causeInvalid, "A %s event is not valid.", kind)
		}
		return nil, err
	}
	if err := payload.check(); err != nil {
		return nil, err
	}
	return payload, nil
}

// Pushed is one room sync that the hosting icebath sends for a room shared with this installation
type Pushed struct {
	Room, Name string
	Members    []Member
	// Authority hosts the room at Epoch, and Latest is the seq for the newest event in its log
	Authority string
	Epoch     int64
	Latest    int64
	// Events follow the events that the copy keeps, oldest first and without gaps
	Events []Event
	// Home shared the room. Label is the name the home gives itself, URL is the home address, and Profile is the local profile with
	// the peer for the home
	Home, Label, URL, Profile string
	// Status is the room work status that the home reports, in JSON. A disbanded room has an empty status
	Status string
	// Work is the work record that the home sent. It stays nil when the home did not send a record
	Work *Evidence
	// Disbanded is when the home disbanded the room, and stays zero while the room lives
	Disbanded time.Time
}

// Replica is the local copy of a room that another icebath hosts
type Replica struct {
	// Room is the room in the copy, with Latest at the newest kept event
	Room Room
	// Known is the seq for the newest event in the home log
	Known int64
	// Home shared the room. Label is the name the home gives itself, URL is the home address, and Profile is the local profile with
	// the peer for the home
	Home, Label, URL, Profile string
	// Status is the room work status that the home last reported, in JSON
	Status string
	// Work is the work record that the home last sent. It stays nil when the home did not send a record
	Work *Evidence
	// Synced is when the home last synced the copy
	Synced time.Time
}

const replicaColumns = "room_id, name, members, authority, epoch, last_seq, latest_seq, event_bytes, home, label, url, profile, status, " +
	"work, disbanded_at, synced_at, created_at, updated_at"

// scanReplica reads the copy in a row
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

// Ingest stores one room sync for a room shared with this installation: the events after the kept events, the roster, the standing
// and the home work record. It refuses ErrRegression for a sync at an epoch older than the kept epoch, and ErrRoomTaken for a room that
// this installation keeps as its own room or as a copy from another home, and then keeps nothing of the sync. Every event is checked
// the way a hosted room checks what it writes (see copyable). The first event that fails a check ends the sync at that event: the
// events before it are kept together with the rest of the sync, and the refusal comes back beside the seq for the newest kept event, so
// the home is told why and sends the rest again from there. It returns the seq for the newest kept event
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
		return 0, refuse(causeInvalid, "A shared room needs an epoch starting at 1 and its log's latest event seq.")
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
			return refuse(causeRegression, "This icebath hosts the room %s at epoch %d.", id, own.Epoch)
		} else if ok {
			return refuse(causeRoomTaken, "The room %s already exists here as a local room.", id)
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
				return refuse(causeFull, "This icebath can keep copies for %d remote rooms at most.", maxReplicas)
			}
		case copied.Home != pushed.Home:
			return refuse(causeRoomTaken, "The room %s is kept here as shared by another icebath.", id)
		case pushed.Epoch < copied.Room.Epoch:
			return refuse(causeRegression, "The room %s is kept here at epoch %d, past the %d sent.", id, copied.Room.Epoch, pushed.Epoch)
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

// copyTail is the newest event that a copy keeps: its seq, epoch and kind. known is false when the copy keeps no event, or when the
// row for that event can't be found
type copyTail struct {
	seq, epoch int64
	kind       string
	known      bool
}

// copyEnd reads the newest event that the copy of the room keeps, at the seq given, in the current write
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

// copiedIDs returns the ids that the copy of the room already keeps among the ids of the sent events after the seq given, in the
// current write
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

// copyRow is one sent event in the form that the copy keeps it: its kind, its author and payload as JSON, and the bytes it takes
type copyRow struct {
	kind           string
	actor, payload []byte
	size           int64
}

// copyable checks one event that the home sends for its copy of the room, the way a hosted room checks what it writes, and returns it
// in the form that the copy keeps it. The event comes right after the newest kept event, names this room when it names one, and holds a
// payload. Its id is well formed and no other event in the copy has it, because a room log never has one id twice and a copy that holds
// it twice could not be continued here. Its author and payload stay within the byte limits that every hosted event stays within, so
// one log read always takes the event, and its payload reads back through Decode. Its author is the one that writes its kind: the user
// or a member with a well formed id, a name with no spaces around it and a well formed profile, the member that owns a reply, the host
// with nothing but its id, and the host of the room at the epoch sent for events at that epoch, or the room itself for its own changes.
// The log starts with the creation of the room at epoch 1 and has it once, ends with its disbanding, and never holds the loss of the
// room, which only the icebath that gave the room up writes and which a home never sends. Every event keeps the epoch of the event
// before it, but a takeover, which starts the epoch after it and names the host of the epoch sent when it starts that epoch. And the
// copy keeps no more events and bytes than its home may write: the event that disbands the room passes every limit, the host and its
// takeovers may use the reserve, and every other event stays within the limits
func copyable(room string, pushed Pushed, event Event, before copyTail, size int64, held map[string]bool) (copyRow, error) {
	if event.Seq != before.seq+1 {
		return copyRow{}, refuse(causeGap, "The events sent for the room %s start at %d, but this icebath only has %d.", room, event.Seq,
			before.seq)
	}
	if event.Room != "" && event.Room != room {
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s belongs to the room %s.", event.Seq, room, event.Room)
	}
	if event.Payload == nil {
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s holds nothing.", event.Seq, room)
	}
	if err := exact(event.ID, "event id"); err != nil {
		return copyRow{}, err
	}
	if held[event.ID] {
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s has the id %s, which an earlier event in the copy has.",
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
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s is over the size limit for a room event.", event.Seq, room)
	}
	kind := event.Payload.Kind()
	payload, err := Decode(kind, string(what))
	if err != nil {
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s is not valid. %s", event.Seq, room, err.Error())
	}
	if err := copiedAuthor(room, pushed, event, payload); err != nil {
		return copyRow{}, err
	}
	switch {
	case kind == KindLoss:
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s says that the room's home gave the room up, which a home "+
			"never sends to a copy.", event.Seq, room)
	case before.kind == KindDisbanding:
		return copyRow{}, refuse(causeInvalid, "The room %s was disbanded at the event %d, so its log has no event %d.", room, before.seq,
			event.Seq)
	case (event.Seq == 1) != (kind == KindCreation):
		return copyRow{}, refuse(causeInvalid, "A room log starts with the room's creation and has it only once, so the event %d sent for "+
			"the room %s is not valid.", event.Seq, room)
	case event.Epoch < 1 || event.Epoch > pushed.Epoch:
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s is at the epoch %d, outside 1 to the room's epoch %d.",
			event.Seq, room, event.Epoch, pushed.Epoch)
	case event.Seq == 1 && event.Epoch != 1:
		return copyRow{}, refuse(causeInvalid, "The room %s was made at the epoch 1, but its creation was sent at the epoch %d.", room,
			event.Epoch)
	}
	if claim, ok := payload.(Claim); ok {
		switch {
		case claim.Epoch != event.Epoch || before.known && event.Epoch != before.epoch+1:
			return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s takes the room over at an epoch that does not come "+
				"right after the epoch of the event before it.", event.Seq, room)
		case claim.Epoch == pushed.Epoch && claim.Authority != pushed.Authority:
			return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s hands the room to %s, but %s hosts it at the epoch "+
				"%d.", event.Seq, room, claim.Authority, pushed.Authority, pushed.Epoch)
		}
	} else if before.known && event.Epoch != before.epoch {
		return copyRow{}, refuse(causeInvalid, "The event %d sent for the room %s is at the epoch %d, but the event before it is at the "+
			"epoch %d, and only a takeover starts a new epoch.", event.Seq, room, event.Epoch, before.epoch)
	}
	grown := int64(len(event.ID) + len(kind) + len(who) + len(what))
	if kind != KindDisbanding {
		events, bytes := int64(MaxEvents), int64(maxRoomBytes)
		if authors[kind] == ActorHost || kind == KindClaim {
			events, bytes = events+reserveEvents, bytes+reserveBytes
		}
		if event.Seq > events || size+grown > bytes {
			return copyRow{}, refuse(causeFull, "The copy of the room %s keeps no more events.", room)
		}
	}
	return copyRow{kind: kind, actor: who, payload: what, size: grown}, nil
}

// copiedAuthor refuses an author that does not write the kind of the event sent for the copy of the room, as author refuses it for
// an event that a hosted room writes
func copiedAuthor(room string, pushed Pushed, event Event, payload Payload) error {
	actor, kind := event.Actor, payload.Kind()
	writer := authors[kind]
	if actor.Kind != writer {
		return refuse(causeInvalid, "A %s event is written by the %s, so the event %d sent for the room %s is not valid.", kind, writer,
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
			return refuse(causeInvalid, "The event %d sent for the room %s changes the room, but the room itself did not write it.",
				event.Seq, room)
		}
	case ActorHost:
		if actor.Name != "" || actor.Profile != "" {
			return refuse(causeInvalid, "The event %d sent for the room %s names its host with more than the host's id.", event.Seq, room)
		}
		if event.Epoch == pushed.Epoch && actor.ID != pushed.Authority {
			return refuse(causeInvalid, "The event %d sent for the room %s is written by %s, but %s hosts the room at the epoch %d.",
				event.Seq, room, actor.ID, pushed.Authority, pushed.Epoch)
		}
	default:
		if actor.Name != jsonx.PyStrip(actor.Name) || utf8.RuneCountInString(actor.Name) > MaxName {
			return refuse(causeInvalid, "An event author's name has %d characters at most and no spaces around it, so the event %d sent "+
				"for the room %s is not valid.", MaxName, event.Seq, room)
		}
		if actor.Profile != "" {
			if err := exact(actor.Profile, "event author profile"); err != nil {
				return err
			}
		}
		if reply, ok := payload.(Reply); ok && actor.ID != reply.Member {
			return refuse(causeInvalid, "A reply must be written by its own member, so the event %d sent for the room %s is not valid.",
				event.Seq, room)
		}
	}
	return nil
}

// Replica returns the local copy of the room. It refuses ErrNoRoom when there is no copy, or when the home disbanded the room and the
// call does not ask for disbanded copies
func (s *Store) Replica(ctx context.Context, room string, disbanded bool) (Replica, error) {
	var copied Replica
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		copied, err = scanReplica(q.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ? AND (disbanded_at IS `+
			`NULL OR ?)`, room, flag(disbanded)))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoRoom
		}
		return err
	})
	return copied, err
}

// Replicas returns the local room copies, the most recently changed first, including copies that the home disbanded when asked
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

// ReplicaEvents reads the copy events after the given seq, oldest first, up to limit events and within the read byte budget. Ingest keeps
// every event within that budget, so a read always takes at least one event while the copy has more. A copy that holds a larger event
// all the same gets a refusal that names the event and how to read past it, never an empty page that a caller reading on would ask for
// again and again
func (s *Store) ReplicaEvents(ctx context.Context, room string, after int64, limit int) (Page, error) {
	if limit < 1 || limit > PageLimit {
		return Page{}, refuse(causeInvalid, "A log read returns between 1 and %d events.", PageLimit)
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
			return refuse(causeInvalid, "The room copy ends at event %d, before the requested position.", copied.Room.Latest)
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
			return refuse(causeInvalid, "The copy of the room %s is missing its events after the event %d.", copied.Room.Name, after)
		}
		return refuse(causeInvalid, "The event %d in the copy of the room %s is too large to read. A read after the event %d goes on "+
			"past it.", next, copied.Room.Name, next)
	})
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// DropReplica drops the copy that the home shared, with every row stored beside it. A copy from another home stays, and the call
// reports false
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
		return t.uncopy(ctx, room)
	})
	return dropped, err
}

// Shed removes a room that this installation gave up to the icebath that took it over, with every row it has, so the id is free to
// return as the copy that the new host shares. A room that this installation hosts stays. The work records for the past epochs here
// never change while the room lives, so the work tables follow the rooms row through the cascade on their links instead of a delete
func (s *Store) Shed(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		found, ok, err := roomOf(ctx, t, room)
		if err != nil || !ok || found.Authority == s.self() {
			return err
		}
		if err := t.forsake(ctx, room); err != nil {
			return err
		}
		// The transport bindings of the sessions the room noted go with those sessions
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
	})
}

// uncopy removes the room copy and every row stored beside it, in the current write
func (t *tx) uncopy(ctx context.Context, room string) error {
	for _, table := range []string{"replica_events", "replica_files", "replica_uploads", "outbox", "replicas"} {
		if _, err := t.ExecContext(ctx, `DELETE FROM `+table+` WHERE room_id = ?`, room); err != nil {
			return err
		}
	}
	return nil
}

// PruneReplicas removes the copies of rooms that their home disbanded longer ago than ReplicaDisbandedKept, and the refused changes
// listed for long enough. It returns how many copies it removed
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
			if err := t.uncopy(ctx, room); err != nil {
				return err
			}
		}
		gone = len(stale)
		_, err = t.ExecContext(ctx, `DELETE FROM outbox WHERE acked = 1 AND created_at <= ?`, t.now.Add(-refusedKept).UnixMilli())
		return err
	})
	return gone, err
}

// Op is a change that a user here queued on a copy for the icebath that hosts the room
type Op struct {
	ID, Room, Op string
	// Params is the change input, in JSON
	Params json.RawMessage
	// Queued is when the change was queued, Acked reports whether the home answered it, and Error is the home refusal, empty when the
	// home made the change
	Queued time.Time
	Acked  bool
	Error  string
}

// Queue queues the change on the room copy for its home, which makes the change at the next sync. It returns the change id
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
			return refuse(causeFull, "%d changes are already queued for room hosts. Wait for them to sync, then try again.", maxQueued)
		}
		_, err := t.ExecContext(ctx, `INSERT INTO outbox (id, ordinal, room_id, op, params, created_at) VALUES (?, (SELECT COALESCE(MAX(`+
			`ordinal), 0) + 1 FROM outbox), ?, ?, ?, ?)`, id, room, op, string(encoded), t.stamp())
		return err
	})
	return id, err
}

// Queued returns the unanswered changes queued for the home on its rooms, the oldest first
func (s *Store) Queued(ctx context.Context, home string) ([]Op, error) {
	return s.ops(ctx, `SELECT o.id, o.room_id, o.op, o.params, o.created_at, o.acked, o.error FROM outbox o JOIN replicas r ON `+
		`r.room_id = o.room_id WHERE r.home = ? AND o.acked = 0 ORDER BY o.ordinal`, home)
}

// Outbox returns the changes queued on the room copy: the changes that wait for the home and the changes it refused, the oldest first
func (s *Store) Outbox(ctx context.Context, room string) ([]Op, error) {
	return s.ops(ctx, `SELECT id, room_id, op, params, created_at, acked, error FROM outbox WHERE room_id = ? ORDER BY ordinal`, room)
}

// ops returns the changes that a query reads, in query order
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

// Answered takes the home answer to a queued change: a change the home made leaves the queue, and a refused change stays listed with
// the reason for a while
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

// ClearOutbox drops every change queued on the room, because a copy continued here no longer has a home to take them
func (s *Store) ClearOutbox(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM outbox WHERE room_id = ?`, room)
		return err
	})
}

// Uploaded is a file, with its bytes, that a user here uploaded to a copy for a message queued for the home
type Uploaded struct {
	File
	Room, Upload, SHA256 string
	Data                 []byte
}

// KeepUpload keeps a file that a user uploads to the room copy until the home takes the message that lists the file. The same upload
// id returns the file kept the first time
func (s *Store) KeepUpload(ctx context.Context, upload Upload) (File, error) {
	if err := exact(upload.ID, "upload id"); err != nil {
		return File{}, err
	}
	if len(upload.Data) == 0 || len(upload.Data) > MaxFileBytes {
		return File{}, refuse(causeFile, "A room file is 1 to %d bytes.", MaxFileBytes)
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
			file.Name, file.Mime, file.Size, hex.EncodeToString(digest[:]), upload.Data, t.stamp(), count, maxUploads,
			bytes+file.Size, maxUploadBytes); err != nil {
			return err
		}
		err := t.QueryRowContext(ctx, `SELECT file_id, kind, name, size, mime FROM replica_uploads WHERE room_id = ? AND file_id = ?`,
			upload.Room, file.ID).Scan(&stored.ID, &stored.Kind, &stored.Name, &stored.Size, &stored.Mime)
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeQuota, "The room keeps no more files for messages not sent yet. Send the message, then upload more.")
		}
		return err
	})
	return stored, err
}

// Uploads returns the files with the given ids that were uploaded to the room copy, with their bytes. It refuses ErrNoFile for an id
// with no upload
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
				return refuse(causeNoFile, "One of the message's files was not uploaded to this room.")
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

// Taken drops the files uploaded to the room copy that the home took with a message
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

// Fetched returns the bytes for a room copy file that the home sent in full. It returns false while some of the bytes are missing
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

// Chunk is one piece of a shared room file that the room home sends, at the given offset
type Chunk struct {
	Room, Event string
	File        File
	SHA256      string
	Offset      int64
	Data        []byte
}

// TakeChunk adds a piece of a file that the copy home sends, in the order the home sends the file. A piece already taken changes
// nothing, and the store drops a file that comes out longer or with another digest, so the file gets requested again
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

// Promote continues the local room copy as a room this installation hosts, at the epoch after the copy epoch: the kept log, then the
// claim event. A member that is a profile on this computer gets seated as a local member, a member on the home gets seated as a remote
// member reached at the home address, and every other member keeps its seat. The home work record stays as the record for the epoch
// before, marked as a past host record. Liveness state never moves with a room, so the store drops any router call claim for the room
// id, and the runner takes a fresh lease. A non-empty owner becomes the room owner unless the room already has an owner. It refuses
// ErrRoomTaken for a room id that the store knows as a live, disbanded or retired room, so a move never grafts a log under an existing
// log. It returns the promoted room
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
			return refuse(causeNoRoom, "This icebath has no copy for a remote room with the id %s.", room)
		}
		if err != nil {
			return err
		}
		switch {
		case !copied.Room.Disbanded.IsZero():
			return refuse(causeNoRoom, "The room %s was disbanded at its home, so it is not continued here.", room)
		case copied.Room.Authority == self:
			return refuse(causeTransition, "This icebath hosts the room %s already.", room)
		}
		if _, ok, err := roomOf(ctx, t, room); err != nil {
			return err
		} else if ok {
			return refuse(causeRoomTaken, "A room with the id %s already exists here.", room)
		}
		if gone, err := retired(ctx, t, room); err != nil {
			return err
		} else if gone {
			return refuse(causeRoomTaken, "The id %s was a disbanded room's here, and is never used again.", room)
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
		for _, table := range []string{"replica_events", "replica_files", "replica_uploads", "replicas"} {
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

// claimID returns the id for the event that records this icebath taking a room over at the epoch
func claimID(epoch int64) string {
	return "system:authority-claimed:" + strconv.FormatInt(epoch, 10)
}

// lossID returns the id for the event that records another icebath taking a room over at the epoch
func lossID(epoch int64) string {
	return "system:authority-lost:" + strconv.FormatInt(epoch, 10)
}

// Demote gives a room this installation hosts up to the icebath that took the room over at a later epoch, and the loss event ends the
// span here in the log. The room shares go, because only the room host shares the room. It returns the room after the change, and the
// same room again for the same host and epoch. It refuses ErrRegression for an epoch that does not come after the room epoch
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
			return refuse(causeRegression, "The room %s is hosted at epoch %d, which %d does not come after.", room, found.Epoch, epoch)
		case found.Authority != s.self():
			return refuse(causeAuthority, "This icebath does not host the room %s, so it has nothing to give up.", room)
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
