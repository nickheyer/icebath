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

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the copies of rooms other icebaths share with this one keep at most
const (
	// Copies kept at once
	maxReplicas = 256
	// How long the copy of a room disbanded at its home stays readable
	ReplicaDisbandedKept = 24 * time.Hour
	// How long a change queued for the home that it refused stays listed
	refusedKept = time.Hour
	// Changes queued for the homes of the copies at once
	maxQueued = 1000
)

// Kinds of the changes a person here queues on a copy for the icebath that hosts the room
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

// What a payload of a kind of event the text holds, refused when it is not well formed
func Decode(kind, raw string) (Payload, error) {
	payload, err := decode(kind, raw)
	if err != nil {
		var refusal *Refusal
		if !errors.As(err, &refusal) {
			return nil, refuse(causeInvalid, "An event of the kind %s does not read as one.", kind)
		}
		return nil, err
	}
	if err := payload.check(); err != nil {
		return nil, err
	}
	return payload, nil
}

// One sync of a room shared with this installation, as the icebath that hosts it sent it
type Pushed struct {
	Room, Name string
	Members    []Member
	// Icebath that hosts it at its epoch, and the seq of the newest event of its log
	Authority string
	Epoch     int64
	Latest    int64
	// Events after those the copy keeps, oldest first and in a row
	Events []Event
	// Icebath it was shared from, what it calls itself, the address it is reached at, and the profile of this installation its peer is
	Home, Label, URL, Profile string
	// How the work of the room stands as the home tells it, as its JSON; empty for a disbanded room
	Status string
	// What the home was doing in the room, nil when it told nothing
	Work *Evidence
	// When it was disbanded, zero while it lives
	Disbanded time.Time
}

// A copy of a room another icebath hosts, as this installation keeps it
type Replica struct {
	// The room as the copy holds it, its Latest the newest event kept
	Room Room
	// Seq of the newest event of the log at the home
	Known int64
	// Icebath it was shared from, what it calls itself, the address it is reached at, and the profile of this installation its peer is
	Home, Label, URL, Profile string
	// How the work of the room stands as the home last told it, as its JSON
	Status string
	// What the home was doing in the room as it last told it, nil when it told nothing
	Work *Evidence
	// When the home last synced it
	Synced time.Time
}

const replicaColumns = "room_id, name, members, authority, epoch, last_seq, latest_seq, event_bytes, home, label, url, profile, status, " +
	"work, disbanded_at, synced_at, created_at, updated_at"

// The copy a row holds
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

// Keeps a sync of a room shared with this installation: its events after those kept, its roster, its standing and what its home was
// doing. Refused with ErrGap for events that do not follow those kept, ErrRegression for a sync at an epoch older than the one kept,
// ErrRoomTaken for a room this installation keeps as one of its own or as a copy of another home's; the seq of the newest event kept
func (s *Store) Ingest(ctx context.Context, pushed Pushed) (int64, error) {
	id, err := ident(pushed.Room, "id of a room")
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
	for _, field := range [][2]string{{pushed.Authority, "icebath that hosts a room"}, {pushed.Home, "icebath a room is shared from"},
		{pushed.Profile, "profile a room is shared with"}} {
		if err := exact(field[0], field[1]); err != nil {
			return 0, err
		}
	}
	if pushed.Epoch < 1 || pushed.Latest < 0 {
		return 0, refuse(causeInvalid, "A room is shared at an epoch from 1, with the seq of the newest event of its log.")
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
	err = s.write(ctx, func(t *tx) error {
		stored = 0
		if own, ok, err := roomOf(ctx, t, id); err != nil {
			return err
		} else if ok && own.Authority == s.self() {
			return refuse(causeRegression, "This icebath hosts the room %s at epoch %d.", id, own.Epoch)
		} else if ok {
			return refuse(causeRoomTaken, "The room %s is kept here as a room of its own.", id)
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
				return refuse(causeFull, "This icebath keeps %d rooms of other icebaths at most.", maxReplicas)
			}
		case copied.Home != pushed.Home:
			return refuse(causeRoomTaken, "The room %s is kept here as shared by another icebath.", id)
		case pushed.Epoch < copied.Room.Epoch:
			return refuse(causeRegression, "The room %s is kept here at epoch %d, past the %d sent.", id, copied.Room.Epoch, pushed.Epoch)
		}
		last, size := copied.Room.Latest, copied.Room.Bytes
		for _, event := range pushed.Events {
			if event.Seq <= last {
				continue
			}
			if event.Seq != last+1 {
				return refuse(causeGap, "The events sent of the room %s start at %d, and this icebath keeps %d of them.", id, event.Seq, last)
			}
			if event.Epoch < 1 || event.Epoch > pushed.Epoch || event.Payload == nil {
				return refuse(causeInvalid, "The event %d sent of the room %s names no epoch it was written at.", event.Seq, id)
			}
			if err := event.Payload.check(); err != nil {
				return err
			}
			if err := exact(event.ID, "id of an event"); err != nil {
				return err
			}
			who, err := json.Marshal(event.Actor)
			if err != nil {
				return err
			}
			what, err := json.Marshal(event.Payload)
			if err != nil {
				return err
			}
			kind := event.Payload.Kind()
			grown := int64(len(event.ID) + len(kind) + len(who) + len(what))
			if size+grown > maxRoomBytes+reserveBytes {
				return refuse(causeFull, "The copy of the room %s keeps no more events.", id)
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO replica_events (room_id, seq, id, kind, actor, epoch, payload, created_at) VALUES `+
				`(?, ?, ?, ?, ?, ?, ?, ?)`, id, event.Seq, event.ID, kind, string(who), event.Epoch, string(what), event.At.UnixMilli()); err != nil {
				return err
			}
			last, size = event.Seq, size+grown
		}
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
	return stored, err
}

// The copy of the room kept here; ErrNoRoom when there is none, or it was disbanded at its home and that is not asked for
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

// The copies of rooms kept here, the one changed last first, those disbanded at their home too when asked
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

// Events of the copy of the room after the seq given, oldest first, as many as asked and no more than one read takes in bytes
func (s *Store) ReplicaEvents(ctx context.Context, room string, after int64, limit int) (Page, error) {
	if limit < 1 || limit > PageLimit {
		return Page{}, refuse(causeInvalid, "A read of a log gives between 1 and %d events at once.", PageLimit)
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
			return refuse(causeInvalid, "The copy of the room ends at event %d, before the one asked after.", copied.Room.Latest)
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
		return nil
	})
	return page, err
}

// Drops the copy of the room shared by the home, with everything kept beside it; nothing for a copy another home shared
func (s *Store) DropReplica(ctx context.Context, room, home string) (bool, error) {
	var dropped bool
	err := s.write(ctx, func(t *tx) error {
		var kept string
		err := t.QueryRowContext(ctx, `SELECT home FROM replicas WHERE room_id = ?`, room).Scan(&kept)
		if errors.Is(err, sql.ErrNoRows) || err == nil && kept != home {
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

// Removes a room this installation gave up to the icebath that took it over, with everything kept of it, its id free to come back as
// the copy its new host shares; nothing for a room this installation hosts
func (s *Store) Shed(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		found, ok, err := roomOf(ctx, t, room)
		if err != nil || !ok || found.Authority == s.self() {
			return err
		}
		if err := t.forsake(ctx, room); err != nil {
			return err
		}
		for _, table := range dependents {
			if _, err := t.ExecContext(ctx, `DELETE FROM `+table[0]+` WHERE `+table[1]+` = ?`, room); err != nil {
				return err
			}
		}
		return nil
	})
}

// Removes the copy of the room and what is kept beside it, in the write at hand
func (t *tx) uncopy(ctx context.Context, room string) error {
	for _, table := range []string{"replica_events", "replica_files", "replica_uploads", "outbox", "replicas"} {
		if _, err := t.ExecContext(ctx, `DELETE FROM `+table+` WHERE room_id = ?`, room); err != nil {
			return err
		}
	}
	return nil
}

// Removes the copies of rooms disbanded at their home longer ago than they are kept, and the refused changes listed long enough; how
// many copies went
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

// A change a person here queued on a copy for the icebath that hosts the room
type Op struct {
	ID, Room, Op string
	// What the change takes, as its JSON
	Params json.RawMessage
	// When it was queued, whether the home answered it, and why it refused it, empty when it made it
	Queued time.Time
	Acked  bool
	Error  string
}

// Queues the change on the copy of the room for its home, which makes it at the next sync; its id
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
			return refuse(causeFull, "%d changes wait for the homes of rooms already. Wait for them to be made, then try again.", maxQueued)
		}
		_, err := t.ExecContext(ctx, `INSERT INTO outbox (id, ordinal, room_id, op, params, created_at) VALUES (?, (SELECT COALESCE(MAX(`+
			`ordinal), 0) + 1 FROM outbox), ?, ?, ?, ?)`, id, room, op, string(encoded), t.stamp())
		return err
	})
	return id, err
}

// The changes queued for the home on its rooms that it did not answer yet, the oldest first
func (s *Store) Queued(ctx context.Context, home string) ([]Op, error) {
	return s.ops(ctx, `SELECT o.id, o.room_id, o.op, o.params, o.created_at, o.acked, o.error FROM outbox o JOIN replicas r ON `+
		`r.room_id = o.room_id WHERE r.home = ? AND o.acked = 0 ORDER BY o.ordinal`, home)
}

// The changes queued on the copy of the room: those that wait for the home, and those it refused, each the oldest first
func (s *Store) Outbox(ctx context.Context, room string) ([]Op, error) {
	return s.ops(ctx, `SELECT id, room_id, op, params, created_at, acked, error FROM outbox WHERE room_id = ? ORDER BY ordinal`, room)
}

// The changes a query gives, in its order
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

// Takes the answer of the home to a change queued for it: a change made goes, one refused stays listed with why for a while
func (s *Store) Answered(ctx context.Context, home, id, refused string) error {
	return s.write(ctx, func(t *tx) error {
		if refused == "" {
			_, err := t.ExecContext(ctx, `DELETE FROM outbox WHERE id = ? AND room_id IN (SELECT room_id FROM replicas WHERE home = ?)`, id, home)
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE outbox SET acked = 1, error = ? WHERE id = ? AND room_id IN (SELECT room_id FROM replicas WHERE `+
			`home = ?)`, strs.Clip(refused, 1000), id, home)
		return err
	})
}

// Lets go of every change queued on the room, as a copy continued here no longer has a home to take them
func (s *Store) ClearOutbox(ctx context.Context, room string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM outbox WHERE room_id = ?`, room)
		return err
	})
}

// A file a person here uploaded to a copy for a message queued for its home, with its bytes
type Uploaded struct {
	File
	Room, Upload, SHA256 string
	Data                 []byte
}

// Keeps a file a person uploads to the copy of the room until the home takes it with the message that lists it; the file kept the first
// time for the same upload id
func (s *Store) KeepUpload(ctx context.Context, upload Upload) (File, error) {
	if err := exact(upload.ID, "id of an upload"); err != nil {
		return File{}, err
	}
	if len(upload.Data) == 0 || len(upload.Data) > MaxFileBytes {
		return File{}, refuse(causeFile, "A file of a room takes 1 to %d bytes.", MaxFileBytes)
	}
	sum := sha256.Sum256([]byte(upload.Room + "\x00" + upload.ID))
	name := bareName(upload.Name)
	kind, mime := classify(name, upload.Mime, upload.Data)
	digest := sha256.Sum256(upload.Data)
	file := File{ID: "att_" + hex.EncodeToString(sum[:16]), Kind: kind, Name: name, Size: int64(len(upload.Data)), Mime: mime}
	if err := file.Check(); err != nil {
		return File{}, err
	}
	var kept File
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
			upload.Room, file.ID).Scan(&kept.ID, &kept.Kind, &kept.Name, &kept.Size, &kept.Mime)
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeQuota, "The room keeps no more files for messages not sent yet. Send the message, then upload more.")
		}
		return err
	})
	return kept, err
}

// The files uploaded to the copy of the room with the ids given, with their bytes; ErrNoFile for one that is not there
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
				return refuse(causeNoFile, "A file of the message was not uploaded to this room.")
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

// Lets go of the files uploaded to the copy of the room that its home took with a message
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

// The bytes of a file of the copy of the room that its home sent whole; false when they did not all come yet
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

// One piece of a file of a shared room its home sends, at the offset given
type Chunk struct {
	Room, Event string
	File        File
	SHA256      string
	Offset      int64
	Data        []byte
}

// Adds a piece of a file the home of the copy sends, in the order the file is sent: a piece already taken changes nothing, and a file
// that comes out longer or with another digest is dropped, to be asked for again
func (s *Store) TakeChunk(ctx context.Context, home string, chunk Chunk) error {
	if chunk.File.Size <= 0 || chunk.File.Size > MaxFileBytes || len(chunk.Data) == 0 {
		return nil
	}
	return s.write(ctx, func(t *tx) error {
		var kept string
		err := t.QueryRowContext(ctx, `SELECT home FROM replicas WHERE room_id = ?`, chunk.Room).Scan(&kept)
		if errors.Is(err, sql.ErrNoRows) || err == nil && kept != home {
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

// Continues the room of the copy kept here as a room this installation hosts, at the epoch after the one it was hosted at: its log as
// kept, then the event that says so. A member that is a profile of this computer is seated as one, a member of the home as a member of
// another icebath reached at the home's address, and every other as it was. What the home was doing is kept as the record of the epoch
// before. The room as it stands after
func (s *Store) Promote(ctx context.Context, room, reason string) (Room, error) {
	reason = strs.Clip(strs.Line(reason), MaxName)
	var promoted Room
	err := s.write(ctx, func(t *tx) error {
		promoted = Room{}
		self := s.self()
		copied, err := scanReplica(t.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ?`, room))
		if errors.Is(err, sql.ErrNoRows) {
			return refuse(causeNoRoom, "No room of another icebath of the id %s is kept here.", room)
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
			return refuse(causeRoomTaken, "A room of the id %s is kept here already.", room)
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
		kept, err := events(ctx, t, `SELECT room_id, seq, id, kind, actor, epoch, payload, created_at FROM replica_events WHERE room_id = ? `+
			`ORDER BY seq`, room)
		if err != nil {
			return err
		}
		for _, event := range kept {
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

// Id of the event that says this icebath took a room over at the epoch
func claimID(epoch int64) string {
	return "system:authority-claimed:" + strconv.FormatInt(epoch, 10)
}

// Id of the event that says another icebath took a room over at the epoch
func lossID(epoch int64) string {
	return "system:authority-lost:" + strconv.FormatInt(epoch, 10)
}

// Gives up the room this installation hosts to the icebath that took it over at a later epoch, the log ending its span here with the
// event that says so; the shares of the room go, as only its host shares it. The room as it stands after, the same again for the same
// host and epoch. ErrRegression for an epoch not past the one the room is at
func (s *Store) Demote(ctx context.Context, room, authority string, epoch int64) (Room, error) {
	if err := exact(authority, "icebath that hosts a room"); err != nil {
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
