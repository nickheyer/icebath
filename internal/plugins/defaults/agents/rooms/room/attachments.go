package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the files of rooms keep at most
const (
	maxRoomFileBytes  = 512 << 20 // committed files of one room
	maxRoomFiles      = 50_000
	maxStoreFileBytes = 2 << 30 // bytes kept for all rooms
	maxStoreFiles     = 200_000
	maxUploadBytes    = 100 << 20 // files of one room not yet part of a message
	maxUploads        = 64
	UploadTTL         = time.Hour // how long a file not part of a written message is kept
)

// Most files one write of a sweep removes
const sweepBatch = 1000

// Bytes to keep as a file of a room
type Upload struct {
	Room string
	ID   string // client id of the upload: the same bytes again under it give the file kept the first time
	Name string
	Mime string // what it is said to be, "" to go by its bytes
	Data []byte
}

// Uploaded files to bind to the event of a message or a reply that will list them
type Commit struct {
	Room  string
	Event string   // id of the event that will list the files
	Files []string // ids
	To    []string // members they are for, every member when empty
	Shown bool     // whoever reads the room may read them: true for messages and replies
}

// One file of a room as its row keeps it
type attachment struct {
	File
	// Id the client uploaded it under, its room, and the event it is committed to, empty while it is not
	upload, room, event string
	// SHA-256 of its bytes in hex, and the blob that holds them
	digest, blob string
	// Members it is for, sorted, and whether whoever reads the room may read it
	recipients []string
	shown      bool
	// uploaded, committed or disbanded
	state string
	// When it goes, in milliseconds since 1970; none for a file kept for good
	expires sql.NullInt64
}

const attachmentColumns = "id, upload_id, room_id, event_id, kind, name, size, mime, sha256, blob_id, recipients, shown, state, expires_at"

// The file a row read with attachmentColumns holds
func scanAttachment(row scanner) (attachment, error) {
	var found attachment
	var event sql.NullString
	var recipients string
	var shown int64
	if err := row.Scan(&found.ID, &found.upload, &found.room, &event, &found.Kind, &found.Name, &found.Size, &found.Mime, &found.digest,
		&found.blob, &recipients, &shown, &found.state, &found.expires); err != nil {
		return attachment{}, err
	}
	if err := json.Unmarshal([]byte(recipients), &found.recipients); err != nil {
		return attachment{}, err
	}
	found.event, found.shown = event.String, shown == 1
	return found, nil
}

// Files a query gives, in its order
func attachmentsOf(ctx context.Context, q sqlitex.Querier, query string, args ...any) ([]attachment, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []attachment
	for rows.Next() {
		found, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, found)
	}
	return out, rows.Err()
}

// The one column of text of every row a query gives, in its order
func texts(ctx context.Context, q sqlitex.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, rows.Err()
}

// Whether the file is past its time at the moment given in milliseconds
func (a attachment) past(now int64) bool {
	return a.expires.Valid && a.expires.Int64 <= now
}

// Whether two reads of a file found it the same: the same file in the same bytes, bound the same way
func (a attachment) same(b attachment) bool {
	return a.File == b.File && a.digest == b.digest && a.blob == b.blob && a.event == b.event && a.state == b.state && a.shown == b.shown
}

// Files the event lists, none for an event of a kind that lists none
func carried(event Event) []File {
	switch said := event.Payload.(type) {
	case Message:
		return said.Files
	case Reply:
		return said.Files
	}
	return nil
}

// The name a file is kept under: the last part of the name given, each character that is no part of a line of text an underscore, at most
// the characters a name takes with its ending kept; file when nothing is left
func bareName(given string) string {
	name := strings.ToValidUTF8(given, "_")
	if at := strings.LastIndexAny(name, `/\`); at >= 0 {
		name = name[at+1:]
	}
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '_'
		}
		return r
	}, name))
	if utf8.RuneCountInString(name) > maxFileName {
		ending := filepath.Ext(name)
		if utf8.RuneCountInString(ending) > 16 {
			ending = ""
		}
		name = strings.TrimSpace(strs.Head(name, maxFileName-utf8.RuneCountInString(ending))) + ending
	}
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}

// The room, the file and the member asked of as the store takes them, a refusal for one that is not well formed; member stays empty for
// whoever reads the room
func asked(room, file, member string) (string, string, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return "", "", err
	}
	if !fileID.MatchString(file) {
		return "", "", refuse(causeFile, "A file of a room is named by the id the room gave it as it was uploaded, and %q is none.", file)
	}
	if member == "" {
		return room, "", nil
	}
	member, err = ident(member, "id of a member")
	return room, member, err
}

// Bytes and count of the files the query sums
func (t *tx) tally(ctx context.Context, query string, args ...any) (int64, int64, error) {
	var size, count int64
	err := t.QueryRowContext(ctx, query, args...).Scan(&size, &count)
	return size, count, err
}

// Blob that holds the bytes of the digest, empty for none
func blobOf(ctx context.Context, q sqlitex.Querier, digest string) (string, error) {
	var blob string
	err := q.QueryRowContext(ctx, `SELECT id FROM blobs WHERE sha256 = ?`, digest).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return blob, err
}

// File of the room kept under the upload id, false for none
func uploadOf(ctx context.Context, q sqlitex.Querier, room, upload string) (attachment, bool, error) {
	found, err := scanAttachment(q.QueryRowContext(ctx, `SELECT `+attachmentColumns+` FROM attachments WHERE room_id = ? AND upload_id = ?`,
		room, upload))
	if errors.Is(err, sql.ErrNoRows) {
		return attachment{}, false, nil
	}
	return found, err == nil, err
}

// Keeps the bytes as a file of the room, state uploaded, expiring after UploadTTL: of the kind and type its bytes and what it was said to
// be give it, under a bare name, its bytes kept once whatever else lists them. The same bytes again under the same upload id give the file
// kept the first time; an upload without an id gets one of its own. ErrFileTaken for other bytes under the id, ErrQuota past what the
// room, its uploads or every room together keep, ErrFile for an empty file or one past the most one file takes, ErrNoRoom for a room that
// is gone or disbanded
func (s *Store) Put(ctx context.Context, upload Upload) (File, error) {
	room, err := ident(upload.Room, "id of a room")
	if err != nil {
		return File{}, err
	}
	id := strings.TrimSpace(upload.ID)
	if id == "" {
		id = "upload-" + strs.Random(16)
	}
	if id, err = ident(id, "id of an upload"); err != nil {
		return File{}, err
	}
	name := bareName(upload.Name)
	size := int64(len(upload.Data))
	switch {
	case size == 0:
		return File{}, refuse(causeFile, "The file %s is empty, so there is nothing to keep of it.", name)
	case size > MaxFileBytes:
		return File{}, refuse(causeFile, "The file %s takes %s, over the %s one file of a room may take.", name, strs.Size(float64(size)),
			strs.Size(MaxFileBytes))
	}
	kind, media := classify(name, upload.Mime, upload.Data)
	made := File{ID: "att_" + strs.Random(16), Kind: kind, Name: name, Size: size, Mime: media}
	if err := made.Check(); err != nil {
		return File{}, err
	}
	sum := sha256.Sum256(upload.Data)
	digest := hex.EncodeToString(sum[:])
	staged, err := s.stage(upload.Data)
	if err != nil {
		return File{}, err
	}
	defer os.Remove(staged)
	// Id the bytes are kept under when no blob holds them yet, the same in every run of the write, so a run that finds them placed by a run
	// before takes them as they are
	fresh := newBlob()
	var kept File
	var gone []string
	var placed bool
	err = s.write(ctx, func(t *tx) error {
		kept, gone, placed = File{}, nil, false
		if _, err := wanted(ctx, t, room, false); err != nil {
			return err
		}
		existing, found, err := uploadOf(ctx, t, room, id)
		if err != nil {
			return err
		}
		// A file committed to an event stays the upload's whatever its time, which the sweep alone decides on
		if found && (existing.state == "committed" || !existing.past(t.stamp())) {
			if existing.Kind != kind || existing.Name != name || existing.Mime != media || existing.Size != size || existing.digest != digest {
				return refuse(causeFileTaken, "The upload %s holds another file already. Upload this one under a new id.", id)
			}
			if err := s.mend(existing.blob, size, digest, staged, upload.Data); err != nil {
				return err
			}
			kept = existing.File
			return nil
		}
		if found {
			// The file uploaded under the id before and never committed is past its time, and the id is free again
			_, dropped, err := t.drop(ctx, []string{existing.ID})
			gone = append(gone, dropped...)
			if err != nil {
				return err
			}
		}
		now := t.stamp()
		used, files, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM attachments WHERE room_id = ? AND state != 'disbanded' `+
			`AND (expires_at IS NULL OR expires_at > ?)`, room, now)
		switch {
		case err != nil:
			return err
		case used+size > maxRoomFileBytes:
			return refuse(causeQuota, "This room keeps %s of files at most, so %s does not fit. Start a new room to share more files.",
				strs.Size(maxRoomFileBytes), name)
		case files+1 > maxRoomFiles:
			return refuse(causeQuota, "This room keeps %s at most. Start a new room to share more files.", strs.Count(maxRoomFiles, "file"))
		}
		waiting, pending, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM attachments WHERE room_id = ? AND state != `+
			`'disbanded' AND expires_at IS NOT NULL AND expires_at > ?`, room, now)
		switch {
		case err != nil:
			return err
		case waiting+size > maxUploadBytes || pending+1 > maxUploads:
			return refuse(causeQuota, "The files of this room that wait to be sent take %s at most, %s of them. Send those first, or wait an "+
				"hour for them to go, then try again.", strs.Size(maxUploadBytes), strs.Count(maxUploads, "file"))
		}
		blob, err := blobOf(ctx, t, digest)
		if err != nil {
			return err
		}
		freed, err := t.roomFor(ctx, size, blob == "")
		gone = append(gone, freed...)
		if err != nil {
			return err
		}
		// Making room may have let go of the bytes looked up, which are then kept anew within the bytes they took
		if blob, err = blobOf(ctx, t, digest); err != nil {
			return err
		}
		if blob != "" {
			if err := s.mend(blob, size, digest, staged, upload.Data); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE blobs SET refs = refs + 1 WHERE id = ?`, blob); err != nil {
				return err
			}
		} else {
			if _, err := s.lay(fresh, size, digest, staged, upload.Data); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO blobs (id, sha256, size, refs, created_at) VALUES (?, ?, ?, 1, ?)`, fresh, digest, size,
				now); err != nil {
				return err
			}
			blob, placed = fresh, true
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO attachments (id, upload_id, room_id, event_id, kind, name, size, mime, sha256, blob_id, `+
			`recipients, shown, state, created_at, updated_at, expires_at) VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, '[]', 0, 'uploaded', `+
			`?, ?, ?)`, made.ID, id, room, kind, name, size, media, digest, blob, now, now, now+UploadTTL.Milliseconds()); err != nil {
			return err
		}
		kept = made
		return nil
	})
	if err != nil || !placed {
		s.unlink([]string{fresh})
	}
	if err != nil {
		return File{}, err
	}
	s.unlink(gone)
	return kept, nil
}

// Makes the bytes kept of a blob whole again where they were damaged or went, from an upload of the same bytes
func (s *Store) mend(blob string, size int64, digest, staged string, data []byte) error {
	wrote, err := s.lay(blob, size, digest, staged, data)
	if err == nil && wrote {
		log.Warn().Str("blob", blob).Str("folder", s.blobFolder()).
			Msg("The bytes kept of a file of the rooms were damaged or gone, so they were written again from an upload of the same bytes")
	}
	return err
}

// Refusal of one more file of the size when every room together keeps the most files they may, its bytes counted only when they are new.
// Files past their time go first to make room for it; the blobs whose bytes go once the write is in
func (t *tx) roomFor(ctx context.Context, size int64, fresh bool) ([]string, error) {
	var gone []string
	for tried := false; ; tried = true {
		var files, kept int64
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE expires_at IS NULL OR expires_at > ?`, t.stamp()).
			Scan(&files); err != nil {
			return gone, err
		}
		if fresh {
			if err := t.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM blobs`).Scan(&kept); err != nil {
				return gone, err
			}
		}
		switch {
		case files+1 <= maxStoreFiles && (!fresh || kept+size <= maxStoreFileBytes):
			return gone, nil
		case tried && files+1 > maxStoreFiles:
			return gone, refuse(causeQuota, "The rooms of this computer keep %s at most. Disband a room you no longer need, then try again.",
				strs.Count(maxStoreFiles, "file"))
		case tried:
			return gone, refuse(causeQuota, "The rooms of this computer keep %s of files at most. Disband a room you no longer need, then try "+
				"again.", strs.Size(maxStoreFileBytes))
		}
		_, dropped, _, err := t.expire(ctx, sweepBatch)
		gone = append(gone, dropped...)
		if err != nil {
			return gone, err
		}
	}
}

// Binds uploaded files to the event of a message or a reply that will list them, state committed, held an hour more until Append keeps
// them with the event: for the members named, every member of the room when none is, and for whoever reads the room when shown. A file
// committed to the event as asked already stays bound as it is, so a commit made again changes nothing, but for one past its hold that
// no sweep took yet, which is held an hour again. ErrNoFile for a file not uploaded to the room, or uploaded and past its time,
// ErrFileTaken for one bound to another event or bound otherwise, ErrQuota past what the room keeps, ErrDamaged for one whose bytes are
// not as they were kept, ErrNoRoom for a room that is gone or disbanded
func (s *Store) Commit(ctx context.Context, commit Commit) ([]File, error) {
	room, err := ident(commit.Room, "id of a room")
	if err != nil {
		return nil, err
	}
	event, err := ident(commit.Event, "id of an event")
	if err != nil {
		return nil, err
	}
	if len(commit.Files) > MaxMessageFiles {
		return nil, refuse(causeFile, "A message carries %d files at most.", MaxMessageFiles)
	}
	listed := map[string]bool{}
	for _, id := range commit.Files {
		if !fileID.MatchString(id) {
			return nil, refuse(causeFile, "A file of a message is named by the id the room gave it as it was uploaded, and %q is none.", id)
		}
		if listed[id] {
			return nil, refuse(causeFile, "The file %s is listed twice in one message.", id)
		}
		listed[id] = true
	}
	to := make([]string, 0, len(commit.To))
	for _, member := range commit.To {
		id, err := ident(member, "id of a member")
		if err != nil {
			return nil, err
		}
		if slices.Contains(to, id) {
			return nil, refuse(causeInvalid, "The member %s is named twice among those the files are for.", id)
		}
		to = append(to, id)
	}
	if len(commit.Files) == 0 {
		return nil, nil
	}
	var out []File
	err = s.write(ctx, func(t *tx) error {
		out = nil
		found, err := wanted(ctx, t, room, false)
		if err != nil {
			return err
		}
		if err := found.seats(to...); err != nil {
			return err
		}
		recipients := slices.Clone(to)
		if len(recipients) == 0 {
			for _, member := range found.Members {
				recipients = append(recipients, member.ID)
			}
		}
		slices.Sort(recipients)
		encoded, err := json.Marshal(recipients)
		if err != nil {
			return err
		}
		now := t.stamp()
		rows := make([]attachment, 0, len(commit.Files))
		var total, adding, more int64
		for _, id := range commit.Files {
			row, err := scanAttachment(t.QueryRowContext(ctx, `SELECT `+attachmentColumns+` FROM attachments WHERE id = ?`, id))
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return refuse(causeNoFile, "There is no file %s in the room. Upload it again, then send it.", id)
			case err != nil:
				return err
			case row.room != room || row.state == "disbanded":
				return refuse(causeNoFile, "There is no file %s in the room. Upload it again, then send it.", id)
			case row.state == "committed" && (row.event != event || !slices.Equal(row.recipients, recipients) || row.shown != commit.Shown):
				return refuse(causeFileTaken, "The file %s is part of another message already. Upload it again to send it with this one.",
					row.Name)
			case row.state == "uploaded" && row.past(now):
				return refuse(causeNoFile, "The file %s was not sent within an hour of its upload, so it is no longer kept. Upload it again, then "+
					"send it.", row.Name)
			}
			if _, err := s.scan(row.blob, row.Size, row.digest, 0, 0); err != nil {
				return s.damaged(row.blob, err)
			}
			total += row.Size
			if row.state == "uploaded" {
				adding, more = adding+row.Size, more+1
			}
			rows = append(rows, row)
		}
		if total > MaxMessageBytes {
			return refuse(causeFile, "The files of one message take %s at most together.", strs.Size(MaxMessageBytes))
		}
		if more > 0 {
			kept, count, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM attachments WHERE room_id = ? AND state = `+
				`'committed' AND (expires_at IS NULL OR expires_at > ?)`, room, now)
			switch {
			case err != nil:
				return err
			case kept+adding > maxRoomFileBytes:
				return refuse(causeQuota, "This room keeps %s of files at most, so the files of this message do not fit. Start a new room to "+
					"share more files.", strs.Size(maxRoomFileBytes))
			case count+more > maxRoomFiles:
				return refuse(causeQuota, "This room keeps %s at most. Start a new room to share more files.", strs.Count(maxRoomFiles, "file"))
			}
		}
		for _, row := range rows {
			if row.state == "uploaded" {
				changed, err := one(t.ExecContext(ctx, `UPDATE attachments SET event_id = ?, recipients = ?, shown = ?, state = 'committed', `+
					`updated_at = ?, expires_at = ? WHERE id = ? AND state = 'uploaded'`, event, string(encoded), flag(commit.Shown), now,
					now+UploadTTL.Milliseconds(), row.ID))
				if err != nil {
					return err
				}
				if !changed {
					return refuse(causeFileTaken, "The file %s changed while it was bound to the message. Send the message again.", row.Name)
				}
			} else if row.past(now) {
				// Committed to this very event and past its hold while no sweep took it yet: held again, as the event is about to be written
				if _, err := t.ExecContext(ctx, `UPDATE attachments SET expires_at = ?, updated_at = ? WHERE id = ? AND state = 'committed' AND `+
					`expires_at IS NOT NULL`, now+UploadTTL.Milliseconds(), now, row.ID); err != nil {
					return err
				}
			}
			out = append(out, row.File)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Lets go of files committed to an event that was never written: each goes back to the uploads of the room for another hour, so the
// message can be sent with it again. A file the event lists once it is in the log stays where it is; how many went back
func (s *Store) Abort(ctx context.Context, room, event string, files []string) (int, error) {
	room, err := ident(room, "id of a room")
	if err != nil {
		return 0, err
	}
	if event, err = ident(event, "id of an event"); err != nil {
		return 0, err
	}
	for _, id := range files {
		if !fileID.MatchString(id) {
			return 0, refuse(causeFile, "A file of a message is named by the id the room gave it as it was uploaded, and %q is none.", id)
		}
	}
	if len(files) == 0 {
		return 0, nil
	}
	var released int
	err = s.write(ctx, func(t *tx) error {
		released = 0
		written, ok, err := eventOf(ctx, t, room, event)
		if err != nil {
			return err
		}
		args := []any{t.stamp(), t.stamp() + UploadTTL.Milliseconds(), room, event}
		for _, id := range files {
			if !ok || !slices.ContainsFunc(carried(written), func(listed File) bool { return listed.ID == id }) {
				args = append(args, id)
			}
		}
		if len(args) == 4 {
			return nil
		}
		result, err := t.ExecContext(ctx, `UPDATE attachments SET event_id = NULL, recipients = '[]', shown = 0, state = 'uploaded', `+
			`updated_at = ?, expires_at = ? WHERE room_id = ? AND event_id = ? AND state = 'committed' AND id IN (`+marks(len(args)-4)+`)`,
			args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		released = int(n)
		return err
	})
	if err != nil {
		return 0, err
	}
	return released, nil
}

// The file of the id as the room keeps it for who asks, at the moment given in milliseconds: whoever reads the room when member is "",
// which reads only the files shown to it, else the member, which reads only the files sent to it. A file shown to whoever reads the room
// is read only once the event it is part of is in the log and lists it as it is kept
func readable(ctx context.Context, q sqlitex.Querier, room, file, member string, now int64) (attachment, error) {
	found, err := scanAttachment(q.QueryRowContext(ctx, `SELECT `+attachmentColumns+` FROM attachments WHERE id = ? AND room_id = ?`, file,
		room))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return attachment{}, refuse(causeNoFile, "There is no file %s in the room %s.", file, room)
	case err != nil:
		return attachment{}, err
	case found.state != "committed" || found.past(now):
		return attachment{}, refuse(causeNoFile, "The file %s is no longer kept in the room.", found.Name)
	case member == "" && !found.shown:
		return attachment{}, refuse(causeNoFile, "The file %s is only for the members it was sent to.", found.Name)
	case member != "" && !slices.Contains(found.recipients, member):
		return attachment{}, refuse(causeNoFile, "The file %s was not sent to the member %s.", found.Name, member)
	}
	if found.shown {
		written, ok, err := eventOf(ctx, q, room, found.event)
		if err != nil {
			return attachment{}, err
		}
		if !ok || !slices.Contains(carried(written), found.File) {
			return attachment{}, refuse(causeNoFile, "The file %s is not part of a message in the room yet.", found.Name)
		}
	}
	return found, nil
}

// The file as the room keeps it and the event it is part of: for whoever reads the room when member is "", else for the member, which
// must be one it was sent to. ErrNoFile for a file that is not in the room, not part of a message in its log yet, past its time, or not
// for who asks
func (s *Store) File(ctx context.Context, room, file, member string) (File, string, error) {
	room, member, err := asked(room, file, member)
	if err != nil {
		return File{}, "", err
	}
	var found attachment
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		found, err = readable(ctx, q, room, file, member, time.Now().UnixMilli())
		return err
	})
	if err != nil {
		return File{}, "", err
	}
	return found.File, found.event, nil
}

// The file and its bytes, read as File reads it and checked against the size and the digest they were kept with. Whoever reads the room
// is given them only while the room is hosted as it was before they were read and the file is as it was. ErrNoFile, ErrDamaged for bytes
// that are not as they were kept, ErrAuthority for a room that changed hands as they were read
func (s *Store) Fetch(ctx context.Context, room, file, member string) (File, []byte, error) {
	return s.fetch(ctx, room, file, member, func(found attachment) ([]byte, error) {
		return s.scan(found.blob, found.Size, found.digest, 0, found.Size)
	})
}

// Length bytes of the file from offset, fewer where it ends before, read as Fetch reads the whole of it: every byte of the file is checked
// against its digest each time, so a part is given only of bytes that are whole
func (s *Store) FetchRange(ctx context.Context, room, file, member string, offset, length int64) (File, []byte, error) {
	if offset < 0 || length < 1 {
		return File{}, nil, refuse(causeInvalid, "A part of a file is read from its start or a place after it, and takes one byte or more.")
	}
	return s.fetch(ctx, room, file, member, func(found attachment) ([]byte, error) {
		if offset >= found.Size {
			return nil, refuse(causeInvalid, "The file %s holds %d bytes, so no part of it starts at byte %d.", found.Name, found.Size, offset)
		}
		return s.scan(found.blob, found.Size, found.digest, offset, length)
	})
}

// The file as it is read for who asks, and what take reads of its bytes. Whoever reads the room is told the room and the file as they
// were before the bytes were read, and is refused when either changed as they were
func (s *Store) fetch(ctx context.Context, room, file, member string, take func(found attachment) ([]byte, error)) (File, []byte, error) {
	room, member, err := asked(room, file, member)
	if err != nil {
		return File{}, nil, err
	}
	look := func() (attachment, Binding, error) {
		var found attachment
		var binding Binding
		err := s.read(ctx, func(q sqlitex.Querier) error {
			if member == "" {
				hosting, ok, err := roomOf(ctx, q, room)
				switch {
				case err != nil:
					return err
				case !ok || !hosting.Live():
					return refuse(causeNoFile, "The room %s is gone, and its files with it.", room)
				}
				binding = hosting.Binding()
			}
			var err error
			found, err = readable(ctx, q, room, file, member, time.Now().UnixMilli())
			return err
		})
		return found, binding, err
	}
	before, binding, err := look()
	if err != nil {
		return File{}, nil, err
	}
	data, err := take(before)
	if err != nil {
		if _, refused := errors.AsType[*Refusal](err); refused {
			return File{}, nil, err
		}
		// A file that went as it was read is gone rather than damaged
		if _, _, gone := look(); gone != nil {
			return File{}, nil, gone
		}
		return File{}, nil, s.damaged(before.blob, err)
	}
	if member == "" {
		after, hosting, err := look()
		switch {
		case err != nil:
			return File{}, nil, err
		case hosting != binding:
			return File{}, nil, refuse(causeAuthority, "Another icebath hosts the room %s now, so its file %s was not read here.", room,
				before.Name)
		case !after.same(before):
			return File{}, nil, refuse(causeNoFile, "The file %s changed as it was read. Open the room again, then try again.", before.Name)
		}
	}
	return before.File, data, nil
}

// Files a room still owes replies that are not in its log yet
type debt struct {
	// A reply of the room runs, is being stopped, or nobody knows how it ended, so any file of the room may still be written with one
	all bool
	// Files the results of replies that ended list while their outcome is not in the log
	files map[string]bool
}

// What the room owes the replies its log does not hold yet: every file while one of its replies runs, is being stopped or was lost, and
// the files the results of replies that ended list while how they ended is not in the log
func owing(ctx context.Context, q sqlitex.Querier, room string) (debt, error) {
	owed := debt{files: map[string]bool{}}
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM tasks WHERE room_id = ? AND status IN ('running', 'stopping', `+
		`'indeterminate'))`, room).Scan(&owed.all); err != nil {
		return debt{}, err
	}
	results, err := texts(ctx, q, `SELECT t.result FROM tasks t WHERE t.room_id = ? AND t.status = 'settled' AND t.result IS NOT NULL AND `+
		`NOT EXISTS (SELECT 1 FROM events e WHERE e.room_id = t.room_id AND e.task = t.id AND e.kind IN ('turn.settled', 'turn.failed', `+
		`'turn.cancelled'))`, room)
	if err != nil {
		return debt{}, err
	}
	for _, kept := range results {
		var result Result
		if err := json.Unmarshal([]byte(kept), &result); err != nil {
			return debt{}, err
		}
		for _, file := range result.Files {
			owed.files[file.ID] = true
		}
	}
	return owed, nil
}

// What the log and the replies of its room say of a committed file: whether the event it is bound to is in the log, whether that event
// lists it as it is kept, and whether a reply of the room still owes it. The debts of each room are read once into debts
func (t *tx) fate(ctx context.Context, row attachment, debts map[string]debt) (written, listed, owed bool, err error) {
	event, ok, err := eventOf(ctx, t, row.room, row.event)
	if err != nil || ok {
		return ok, ok && slices.Contains(carried(event), row.File), false, err
	}
	held, known := debts[row.room]
	if !known {
		if held, err = owing(ctx, t, row.room); err != nil {
			return false, false, false, err
		}
		debts[row.room] = held
	}
	return false, false, held.all || held.files[row.ID], nil
}

// Unbinds a committed file still held for its event, past its time from now on, so the next sweep removes it; one kept for good stays
func (t *tx) release(ctx context.Context, id string) (bool, error) {
	return one(t.ExecContext(ctx, `UPDATE attachments SET event_id = NULL, recipients = '[]', shown = 0, state = 'uploaded', `+
		`updated_at = ?, expires_at = ? WHERE id = ? AND state = 'committed' AND expires_at IS NOT NULL`, t.stamp(), t.stamp(), id))
}

// Holds a committed file a reply of its room still owes two hours on from now, so it is there when the reply is written: the reconcile
// that runs every hour holds it again before that is over
func (t *tx) hold(ctx context.Context, id string) (bool, error) {
	until := t.stamp() + 2*UploadTTL.Milliseconds()
	return one(t.ExecContext(ctx, `UPDATE attachments SET expires_at = ?, updated_at = ? WHERE id = ? AND expires_at < ?`, until, t.stamp(),
		id, until))
}

// Keeps a committed file for good, as the event that lists it is in the log
func (t *tx) keep(ctx context.Context, id string) (bool, error) {
	return one(t.ExecContext(ctx, `UPDATE attachments SET expires_at = NULL, updated_at = ? WHERE id = ?`, t.stamp(), id))
}

// Keeps for good the committed files whose event is in the log and lists them, and lets go of those whose event never came: one bound to
// an event that came without it, and one whose hour is over while no reply of its room owes it, which the next sweep removes. A file a
// reply still owes is held two hours on, so it is there when the reply is written however long the reply waits for its turn in the log;
// how many changed
func (s *Store) Reconcile(ctx context.Context) (int, error) {
	var changed int
	err := s.write(ctx, func(t *tx) error {
		changed = 0
		held, err := attachmentsOf(ctx, t, `SELECT `+attachmentColumns+` FROM attachments WHERE state = 'committed' AND expires_at IS NOT `+
			`NULL ORDER BY room_id, id`)
		if err != nil {
			return err
		}
		debts := map[string]debt{}
		for _, row := range held {
			written, listed, owed, err := t.fate(ctx, row, debts)
			if err != nil {
				return err
			}
			var moved bool
			switch {
			case listed:
				moved, err = t.keep(ctx, row.ID)
			case written || !owed && row.past(t.stamp()):
				moved, err = t.release(ctx, row.ID)
			case owed:
				moved, err = t.hold(ctx, row.ID)
			}
			if err != nil {
				return err
			}
			if moved {
				changed++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return changed, nil
}

// Removes up to limit files past their time, the first to go first. A committed one whose event is in the log and lists it is kept for
// good instead, and one a reply of its room still owes is held two hours on. How many went, the blobs whose bytes go once the write is in,
// and whether more may be past their time
func (t *tx) expire(ctx context.Context, limit int) (int, []string, bool, error) {
	due, err := attachmentsOf(ctx, t, `SELECT `+attachmentColumns+` FROM attachments WHERE expires_at IS NOT NULL AND expires_at <= ? ORDER `+
		`BY expires_at, id LIMIT ?`, t.stamp(), limit)
	if err != nil {
		return 0, nil, false, err
	}
	debts := map[string]debt{}
	var doomed []string
	for _, row := range due {
		if row.state == "committed" {
			_, listed, owed, err := t.fate(ctx, row, debts)
			switch {
			case err != nil:
				return 0, nil, false, err
			case listed:
				if _, err := t.keep(ctx, row.ID); err != nil {
					return 0, nil, false, err
				}
				continue
			case owed:
				if _, err := t.hold(ctx, row.ID); err != nil {
					return 0, nil, false, err
				}
				continue
			}
		}
		doomed = append(doomed, row.ID)
	}
	removed, gone, err := t.drop(ctx, doomed)
	if err != nil {
		return 0, nil, false, err
	}
	return removed, gone, len(due) == limit, nil
}

// Removes the files of the ids that are past their time as the write stands, and the blobs no file lists any more: how many files went,
// and the ids of those blobs, whose bytes go once the write is in. The statement that removes a file tests its time itself, so a file
// kept for good, as Append keeps the files of the event it writes, is never removed, whatever was read of it before. The count of the
// files of each blob left is set from the files that list it
func (t *tx) drop(ctx context.Context, ids []string) (int, []string, error) {
	if len(ids) == 0 {
		return 0, nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	held, err := texts(ctx, t, `SELECT DISTINCT blob_id FROM attachments WHERE id IN (`+marks(len(args))+`)`, args...)
	if err != nil {
		return 0, nil, err
	}
	result, err := t.ExecContext(ctx, `DELETE FROM attachments WHERE id IN (`+marks(len(args))+`) AND expires_at IS NOT NULL AND `+
		`expires_at <= ?`, append(args, t.stamp())...)
	if err != nil {
		return 0, nil, err
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, nil, err
	}
	if len(held) == 0 {
		return int(removed), nil, nil
	}
	blobs := make([]any, len(held))
	for i, blob := range held {
		blobs[i] = blob
	}
	gone, err := texts(ctx, t, `SELECT id FROM blobs WHERE id IN (`+marks(len(blobs))+`) AND NOT EXISTS (SELECT 1 FROM attachments a WHERE `+
		`a.blob_id = blobs.id)`, blobs...)
	if err != nil {
		return 0, nil, err
	}
	if len(gone) > 0 {
		unlisted := make([]any, len(gone))
		for i, blob := range gone {
			unlisted[i] = blob
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM blobs WHERE id IN (`+marks(len(unlisted))+`)`, unlisted...); err != nil {
			return 0, nil, err
		}
	}
	if _, err := t.ExecContext(ctx, `UPDATE blobs SET refs = (SELECT COUNT(*) FROM attachments a WHERE a.blob_id = blobs.id) WHERE id IN (`+
		marks(len(blobs))+`)`, blobs...); err != nil {
		return 0, nil, err
	}
	return int(removed), gone, nil
}

// Removes files past their time, bytes nothing lists any more, and files on disk no row knows; how many files went. A committed file whose
// event is in the log and lists it is kept for good rather than removed, and one a reply still owes is held two hours on. It goes a
// thousand files a write, and every icebath may sweep the same rooms at once
func (s *Store) Sweep(ctx context.Context) (int, error) {
	total := 0
	for {
		var removed int
		var gone []string
		var more bool
		err := s.write(ctx, func(t *tx) error {
			var err error
			removed, gone, more, err = t.expire(ctx, sweepBatch)
			return err
		})
		if err != nil {
			return total, err
		}
		s.unlink(gone)
		total += removed
		if !more {
			break
		}
	}
	// Bytes no file lists, which a write that left the count of the files of a blob wrong leaves behind, go too, and every count is set
	// again from the files that list the blob
	var unlisted []string
	err := s.write(ctx, func(t *tx) error {
		var err error
		unlisted, err = texts(ctx, t, `SELECT id FROM blobs WHERE NOT EXISTS (SELECT 1 FROM attachments a WHERE a.blob_id = blobs.id)`)
		if err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM blobs WHERE NOT EXISTS (SELECT 1 FROM attachments a WHERE a.blob_id = blobs.id)`)
		if err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `UPDATE blobs SET refs = (SELECT COUNT(*) FROM attachments a WHERE a.blob_id = blobs.id) WHERE refs != `+
			`(SELECT COUNT(*) FROM attachments a WHERE a.blob_id = blobs.id)`)
		return err
	})
	if err != nil {
		return total, err
	}
	s.unlink(unlisted)
	stray, err := s.strays(ctx)
	return total + stray, err
}
