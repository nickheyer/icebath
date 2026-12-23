package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Staged is a file uploaded to a room that no message carries yet.
type Staged struct {
	File
	// Upload ID for the stored file.
	Upload string
	// Upload time.
	Uploaded time.Time
	// Deletion time for the sweep. A copied room keeps its uploads until they are sent or withdrawn, and leaves this zero.
	Expires time.Time
}

// Staged returns the pending uploads in a locally hosted room that have not expired, newest first.
func (s *Store) Staged(ctx context.Context, room string) ([]Staged, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return nil, err
	}
	var out []Staged
	err = s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT id, upload_id, kind, name, size, mime, created_at, expires_at FROM attachments WHERE `+
			`room_id = ? AND state = 'uploaded' AND expires_at > ? ORDER BY created_at DESC, id`, room, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kept Staged
			var uploaded, expires int64
			if err := rows.Scan(&kept.ID, &kept.Upload, &kept.Kind, &kept.Name, &kept.Size, &kept.Mime, &uploaded, &expires); err != nil {
				return err
			}
			kept.Uploaded, kept.Expires = time.UnixMilli(uploaded), time.UnixMilli(expires)
			out = append(out, kept)
		}
		return rows.Err()
	})
	return out, err
}

// Withdraw deletes the upload stored under upload in a locally hosted room while it waits for a message, and returns its file. It reports
// false when no such upload is left, and refuses an upload already attached to a message.
func (s *Store) Withdraw(ctx context.Context, room, upload string) (File, bool, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return File{}, false, err
	}
	if upload, err = ident(upload, "upload id"); err != nil {
		return File{}, false, err
	}
	var kept File
	var found bool
	var gone []string
	err = s.write(ctx, func(t *tx) error {
		kept, found, gone = File{}, false, nil
		existing, ok, err := uploadOf(ctx, t, room, upload)
		switch {
		case err != nil:
			return err
		case !ok:
			return nil
		case existing.state == "committed":
			return refuse(causeFileTaken, "Upload %s is already attached to a message in this room, so it cannot be withdrawn.", upload)
		case existing.state != "uploaded":
			return nil
		}
		if _, err := t.ExecContext(ctx, `UPDATE attachments SET expires_at = ?, updated_at = ? WHERE id = ? AND state = 'uploaded'`,
			t.stamp(), t.stamp(), existing.ID); err != nil {
			return err
		}
		removed, dropped, err := t.drop(ctx, []string{existing.ID})
		if err != nil {
			return err
		}
		kept, found, gone = existing.File, removed > 0, dropped
		return nil
	})
	if err != nil {
		return File{}, false, err
	}
	s.unlink(gone)
	return kept, found, nil
}

// StagedCopies returns the uploads kept here for later messages in a copied room, newest first.
func (s *Store) StagedCopies(ctx context.Context, room string) ([]Staged, error) {
	var out []Staged
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT file_id, upload_id, kind, name, size, mime, created_at FROM replica_uploads WHERE room_id = ? `+
			`ORDER BY created_at DESC, file_id`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var kept Staged
			var uploaded int64
			if err := rows.Scan(&kept.ID, &kept.Upload, &kept.Kind, &kept.Name, &kept.Size, &kept.Mime, &uploaded); err != nil {
				return err
			}
			kept.Uploaded = time.UnixMilli(uploaded)
			out = append(out, kept)
		}
		return rows.Err()
	})
	return out, err
}

// WithdrawCopy deletes the upload kept for a copied room under upload and returns its file. It reports false when no such upload is
// left, and refuses an upload that a message queued for the host carries.
func (s *Store) WithdrawCopy(ctx context.Context, room, upload string) (File, bool, error) {
	upload = strings.TrimSpace(upload)
	if err := exact(upload, "upload id"); err != nil {
		return File{}, false, err
	}
	var kept File
	var found bool
	err := s.write(ctx, func(t *tx) error {
		kept, found = File{}, false
		err := t.QueryRowContext(ctx, `SELECT file_id, kind, name, size, mime FROM replica_uploads WHERE room_id = ? AND upload_id = ?`,
			room, upload).Scan(&kept.ID, &kept.Kind, &kept.Name, &kept.Size, &kept.Mime)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		queued, err := texts(ctx, t, `SELECT params FROM outbox WHERE room_id = ? AND op = ? AND acked = 0`, room, OpSend)
		if err != nil {
			return err
		}
		for _, params := range queued {
			var sent struct {
				Files []File `json:"files"`
			}
			if json.Unmarshal([]byte(params), &sent) == nil && slices.ContainsFunc(sent.Files, func(file File) bool { return file.ID == kept.ID }) {
				return refuse(causeFileTaken, "Upload %s goes with a message queued for the host, so it cannot be withdrawn.", upload)
			}
		}
		found, err = one(t.ExecContext(ctx, `DELETE FROM replica_uploads WHERE room_id = ? AND file_id = ?`, room, kept.ID))
		return err
	})
	if err != nil || !found {
		return File{}, false, err
	}
	return kept, true, nil
}
