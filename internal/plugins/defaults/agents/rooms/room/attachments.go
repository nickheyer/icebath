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

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Room attachment quota limits and expiration TTL.
const (
	// MaxRoomFileBytes and MaxRoomFiles cap the committed attachments of one room.
	MaxRoomFileBytes = 512 << 20
	MaxRoomFiles     = 50_000
	// maxStoreFileBytes and maxStoreFiles cap the attachments of every local room together.
	maxStoreFileBytes = 2 << 30
	maxStoreFiles     = 200_000
	// MaxUploadBytes and MaxUploads cap the uploads of one room that no message carries yet.
	MaxUploadBytes = 100 << 20
	MaxUploads     = 64
	// UploadTTL is how long an upload that no message carries stays before it is swept.
	UploadTTL = time.Hour
)

// sweepBatch caps the rows deleted per expiration pass.
const sweepBatch = 1000

// Upload describes a pending attachment upload for a room.
type Upload struct {
	Room string
	ID   string // client upload ID for idempotent retries
	Name string
	Mime string // declared media type, or "" to detect automatically
	Data []byte
}

// Commit binds uploaded attachments to a future message or reply event.
type Commit struct {
	Room  string
	Event string   // target event ID
	Files []string // attachment IDs
	To    []string // recipient member IDs, or empty for all members
	Shown bool     // whether room readers can access these attachments
}

// attachment represents a row in the attachments table.
type attachment struct {
	File
	// Client upload ID, owning room ID, and committed event ID (empty until committed).
	upload, room, event string
	// SHA-256 hex digest and backing blob ID.
	digest, blob string
	// Sorted recipient member IDs and visibility flag.
	recipients []string
	shown      bool
	// Lifecycle state: uploaded, committed, or disbanded.
	state string
	// Expiration timestamp in Unix milliseconds, or NULL when permanently retained.
	expires sql.NullInt64
}

const attachmentColumns = "id, upload_id, room_id, event_id, kind, name, size, mime, sha256, blob_id, recipients, shown, state, expires_at"

// scanAttachment scans one attachment row matching attachmentColumns.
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

// attachmentsOf queries and scans matching attachment rows in query order.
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

// texts scans single-column string query results in query order.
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

// past reports whether the attachment has expired at timestamp now (Unix ms).
func (a attachment) past(now int64) bool {
	return a.expires.Valid && a.expires.Int64 <= now
}

// same reports whether two attachment records share identical metadata, content digest, blob, event, state, and visibility.
func (a attachment) same(b attachment) bool {
	return a.File == b.File && a.digest == b.digest && a.blob == b.blob && a.event == b.event && a.state == b.state && a.shown == b.shown
}

// carried extracts the attached files from Message or Reply events.
func carried(event Event) []File {
	switch said := event.Payload.(type) {
	case Message:
		return said.Files
	case Reply:
		return said.Files
	}
	return nil
}

// bareName reduces an attachment filename to its last path element within MaxFileName runes, with invalid UTF-8, control
// characters and invisible format characters (such as bidirectional overrides) replaced by "_", so a stored name never reaches
// another folder and always shows the characters it has.
func bareName(given string) string {
	name := strings.ToValidUTF8(given, "_")
	if at := strings.LastIndexAny(name, `/\`); at >= 0 {
		name = name[at+1:]
	}
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '_'
		}
		return r
	}, name))
	if utf8.RuneCountInString(name) > MaxFileName {
		ending := filepath.Ext(name)
		if utf8.RuneCountInString(ending) > 16 {
			ending = ""
		}
		name = strings.TrimSpace(strs.Head(name, MaxFileName-utf8.RuneCountInString(ending))) + ending
	}
	if name == "" || name == "." || name == ".." {
		return "file"
	}
	return name
}

// asked validates room ID, attachment ID, and optional member ID (empty for room readers).
func asked(room, file, member string) (string, string, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return "", "", err
	}
	if !fileID().MatchString(file) {
		return "", "", refuse(causeFile, "%q is not a valid room file ID. Use the ID returned by the upload.", file)
	}
	if member == "" {
		return room, "", nil
	}
	member, err = ident(member, "member id")
	return room, member, err
}

// tally returns the total size and count summed by a query.
func (t *tx) tally(ctx context.Context, query string, args ...any) (int64, int64, error) {
	var size, count int64
	err := t.QueryRowContext(ctx, query, args...).Scan(&size, &count)
	return size, count, err
}

// blobOf returns the blob ID for sha256 digest, or "" if not present.
func blobOf(ctx context.Context, q sqlitex.Querier, digest string) (string, error) {
	var blob string
	err := q.QueryRowContext(ctx, `SELECT id FROM blobs WHERE sha256 = ?`, digest).Scan(&blob)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return blob, err
}

// uploadOf fetches a room attachment by upload ID, returning false when not found.
func uploadOf(ctx context.Context, q sqlitex.Querier, room, upload string) (attachment, bool, error) {
	found, err := scanAttachment(q.QueryRowContext(ctx, `SELECT `+attachmentColumns+` FROM attachments WHERE room_id = ? AND upload_id = ?`,
		room, upload))
	if errors.Is(err, sql.ErrNoRows) {
		return attachment{}, false, nil
	}
	return found, err == nil, err
}

// Put stores upload in uploaded state for UploadTTL, deduplicating content blobs and enforcing quotas.
// Retrying with identical content under the same upload ID returns the original File.
func (s *Store) Put(ctx context.Context, upload Upload) (File, error) {
	room, err := ident(upload.Room, "room id")
	if err != nil {
		return File{}, err
	}
	id := strings.TrimSpace(upload.ID)
	if id == "" {
		id = "upload-" + strs.Random(16)
	}
	if id, err = ident(id, "upload id"); err != nil {
		return File{}, err
	}
	name := bareName(upload.Name)
	size := int64(len(upload.Data))
	switch {
	case size == 0:
		return File{}, refuse(causeFile, "File %s is empty and was not stored.", name)
	case size > MaxFileBytes:
		return File{}, refuse(causeFile, "File %s (%s) exceeds the %s per-file limit.", name, strs.Size(float64(size)),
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
	// Reuse a fixed fresh blob ID across SQLite write retries so an already-placed blob is recognized.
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
		// Committed attachments stay associated with their upload ID until swept.
		if found && (existing.state == "committed" || !existing.past(t.stamp())) {
			if existing.Kind != kind || existing.Name != name || existing.Mime != media || existing.Size != size || existing.digest != digest {
				return refuse(causeFileTaken, "Upload ID %s already contains a different file. Use a new upload ID.", id)
			}
			if err := s.mend(existing.blob, size, digest, staged, upload.Data); err != nil {
				return err
			}
			kept = existing.File
			return nil
		}
		if found {
			// Replace expired uncommitted attachment so the upload ID can be reused.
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
		case used+size > MaxRoomFileBytes:
			return refuse(causeQuota, "Room attachment storage is limited to %s (%s does not fit). Start a new room to share more files.",
				strs.Size(MaxRoomFileBytes), name)
		case files+1 > MaxRoomFiles:
			return refuse(causeQuota, "Room attachment count is limited to %s. Start a new room to share more files.", strs.Count(MaxRoomFiles, "file"))
		}
		waiting, pending, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM attachments WHERE room_id = ? AND state != `+
			`'disbanded' AND expires_at IS NOT NULL AND expires_at > ?`, room, now)
		switch {
		case err != nil:
			return err
		case waiting+size > MaxUploadBytes || pending+1 > MaxUploads:
			return refuse(causeQuota, "Pending uploads in a room are limited to %s and %s. Send them first, withdraw some with "+
				"/rooms withdraw %s <upload>, or wait an hour for them to expire.", strs.Size(MaxUploadBytes), strs.Count(MaxUploads, "file"),
				room)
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
		// Re-query in case expiration reclaimed an existing blob with the same digest.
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

// mend repairs missing or corrupted blob content using verified data from an identical upload.
func (s *Store) mend(blob string, size int64, digest, staged string, data []byte) error {
	wrote, err := s.lay(blob, size, digest, staged, data)
	if err == nil && wrote {
		log.Warn().Str("blob", blob).Str("folder", s.blobFolder()).
			Msg("Repaired missing or corrupted room blob from identical upload")
	}
	return err
}

// roomFor enforces store-wide attachment quotas, expiring old rows before rejecting new uploads.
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
			return gone, refuse(causeQuota, "Local rooms are limited to %s total. Disband an unused room and try again.",
				strs.Count(maxStoreFiles, "file"))
		case tried:
			return gone, refuse(causeQuota, "Local rooms are limited to %s in total attachment storage. Disband an unused room and try again.",
				strs.Size(maxStoreFileBytes))
		}
		_, dropped, _, err := t.expire(ctx, sweepBatch)
		gone = append(gone, dropped...)
		if err != nil {
			return gone, err
		}
	}
}

// Commit binds uploaded files to a pending event for UploadTTL until Append permanently retains them.
func (s *Store) Commit(ctx context.Context, commit Commit) ([]File, error) {
	room, err := ident(commit.Room, "room id")
	if err != nil {
		return nil, err
	}
	event, err := ident(commit.Event, "event id")
	if err != nil {
		return nil, err
	}
	if len(commit.Files) > MaxMessageFiles {
		return nil, refuse(causeFile, "A message can have at most %d files.", MaxMessageFiles)
	}
	listed := map[string]bool{}
	valid := fileID()
	for _, id := range commit.Files {
		if !valid.MatchString(id) {
			return nil, refuse(causeFile, "%q is not a valid room file ID. Use the ID returned by the upload.", id)
		}
		if listed[id] {
			return nil, refuse(causeFile, "File %s is listed twice in the same message.", id)
		}
		listed[id] = true
	}
	to := make([]string, 0, len(commit.To))
	for _, member := range commit.To {
		id, err := ident(member, "member id")
		if err != nil {
			return nil, err
		}
		if slices.Contains(to, id) {
			return nil, refuse(causeInvalid, "Member %s is listed twice in file recipients.", id)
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
				return refuse(causeNoFile, "File %s is not in this room. Upload it again before sending.", id)
			case err != nil:
				return err
			case row.room != room || row.state == "disbanded":
				return refuse(causeNoFile, "File %s is not in this room. Upload it again before sending.", id)
			case row.state == "committed" && (row.event != event || !slices.Equal(row.recipients, recipients) || row.shown != commit.Shown):
				return refuse(causeFileTaken, "File %s is already bound to another message. Upload it again to attach it here.",
					row.Name)
			case row.state == "uploaded" && row.past(now):
				return refuse(causeNoFile, "File %s expired before being sent. Upload it again before sending.",
					row.Name)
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
			return refuse(causeFile, "Attachments on one message cannot exceed %s total.", strs.Size(MaxMessageBytes))
		}
		if more > 0 {
			kept, count, err := t.tally(ctx, `SELECT COALESCE(SUM(size), 0), COUNT(*) FROM attachments WHERE room_id = ? AND state = `+
				`'committed' AND (expires_at IS NULL OR expires_at > ?)`, room, now)
			switch {
			case err != nil:
				return err
			case kept+adding > MaxRoomFileBytes:
				return refuse(causeQuota, "Room attachment storage is limited to %s (these files do not fit). Start a new room to "+
					"share more files.", strs.Size(MaxRoomFileBytes))
			case count+more > MaxRoomFiles:
				return refuse(causeQuota, "Room attachment count is limited to %s. Start a new room to share more files.", strs.Count(MaxRoomFiles, "file"))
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
					return refuse(causeFileTaken, "File %s changed while being bound to the message. Resend the message.", row.Name)
				}
			} else if row.past(now) {
				// Extend expired hold on idempotent commit retry if sweep has not collected it yet.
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

// Abort releases uncommitted attachments back to uploaded state if the target event was not logged, returning the released count.
func (s *Store) Abort(ctx context.Context, room, event string, files []string) (int, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return 0, err
	}
	if event, err = ident(event, "event id"); err != nil {
		return 0, err
	}
	valid := fileID()
	for _, id := range files {
		if !valid.MatchString(id) {
			return 0, refuse(causeFile, "%q is not a valid room file ID. Use the ID returned by the upload.", id)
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

// readable verifies attachment access permissions for member (empty for general room readers) at timestamp now.
func readable(ctx context.Context, q sqlitex.Querier, room, file, member string, now int64) (attachment, error) {
	found, err := scanAttachment(q.QueryRowContext(ctx, `SELECT `+attachmentColumns+` FROM attachments WHERE id = ? AND room_id = ?`, file,
		room))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return attachment{}, refuse(causeNoFile, "File %s does not exist in room %s.", file, room)
	case err != nil:
		return attachment{}, err
	case found.state != "committed" || found.past(now):
		return attachment{}, refuse(causeNoFile, "File %s is no longer available in this room.", found.Name)
	case member == "" && !found.shown:
		return attachment{}, refuse(causeNoFile, "The file %s is restricted to its recipients.", found.Name)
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

// File returns metadata and owning event ID for an attachment accessible to member (empty for room readers).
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

// Fetch reads and verifies an attachment's full contents for member (empty for room readers).
// For room readers, verifies the room authority and attachment state remained unchanged across the read.
func (s *Store) Fetch(ctx context.Context, room, file, member string) (File, []byte, error) {
	return s.fetch(ctx, room, file, member, func(found attachment) ([]byte, error) {
		return s.scan(found.blob, found.Size, found.digest, 0, found.Size)
	})
}

// FetchRange reads up to length bytes starting at offset after verifying the full blob digest.
func (s *Store) FetchRange(ctx context.Context, room, file, member string, offset, length int64) (File, []byte, error) {
	if offset < 0 || length < 1 {
		return File{}, nil, refuse(causeInvalid, "Byte range reads require a non-negative offset and positive length.")
	}
	return s.fetch(ctx, room, file, member, func(found attachment) ([]byte, error) {
		if offset >= found.Size {
			return nil, refuse(causeInvalid, "Offset %d is out of range for %d-byte file %s.", offset, found.Size, found.Name)
		}
		return s.scan(found.blob, found.Size, found.digest, offset, length)
	})
}

// fetch checks access permissions, executes take, and re-verifies consistency for room readers.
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
					return refuse(causeNoFile, "Room %s no longer exists.", room)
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
		// Treat concurrently deleted attachments as missing rather than damaged.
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
			return File{}, nil, refuse(causeAuthority, "Room %s moved to another host icebath, so file %s was not read here.", room,
				before.Name)
		case !after.same(before):
			return File{}, nil, refuse(causeNoFile, "File %s changed during read. Reopen the room and try again.", before.Name)
		}
	}
	return before.File, data, nil
}

// debt tracks attachments potentially needed by pending reply tasks not yet recorded in the room log.
type debt struct {
	// True if any room task is running, stopping, or indeterminate, making any committed file potentially needed.
	all bool
	// Attachment IDs referenced by settled tasks with outcomes missing from the room log.
	files map[string]bool
}

// owing inspects active or unlogged tasks in room to determine which committed files must be retained.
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

// fate determines whether row is already logged, referenced by its logged event, or still needed by pending tasks.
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

// release unbinds a non-permanent committed attachment and marks it immediately expired for sweeping.
func (t *tx) release(ctx context.Context, id string) (bool, error) {
	return one(t.ExecContext(ctx, `UPDATE attachments SET event_id = NULL, recipients = '[]', shown = 0, state = 'uploaded', `+
		`updated_at = ?, expires_at = ? WHERE id = ? AND state = 'committed' AND expires_at IS NOT NULL`, t.stamp(), t.stamp(), id))
}

// hold extends expiration by 2*UploadTTL for a committed attachment still needed by an unlogged task.
func (t *tx) hold(ctx context.Context, id string) (bool, error) {
	until := t.stamp() + 2*UploadTTL.Milliseconds()
	return one(t.ExecContext(ctx, `UPDATE attachments SET expires_at = ?, updated_at = ? WHERE id = ? AND expires_at < ?`, until, t.stamp(),
		id, until))
}

// keep marks a committed attachment permanent after verifying its owning event exists in the log.
func (t *tx) keep(ctx context.Context, id string) (bool, error) {
	return one(t.ExecContext(ctx, `UPDATE attachments SET expires_at = NULL, updated_at = ? WHERE id = ?`, t.stamp(), id))
}

// Reconcile finalizes committed attachments with events already in the log, extends holds for unlogged tasks,
// and releases orphaned or expired bindings. Returns the count of updated rows.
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

// expire deletes up to limit expired attachments, promoting or holding any committed attachments now confirmed or owed.
// Returns deleted count, unreferenced blob IDs, and whether more expired rows may remain.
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

// drop deletes expired attachments for ids, removes unreferenced blob rows, and recalculates refs for kept blobs.
// Returns deleted row count and unreferenced blob IDs for post-commit file deletion.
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

// Sweep removes expired attachments, unreferenced blobs, and orphaned disk files in batches, returning total removed items.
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
	// Clean up orphaned blob rows and reconcile ref counts from remaining attachments.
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
