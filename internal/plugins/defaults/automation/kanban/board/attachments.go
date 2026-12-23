package board

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SQL columns matching scanAttachment field order.
const attachmentColumns = "id, task_id, filename, stored_path, content_type, size, uploaded_by, created_at"

// scanAttachment scans a row selected with attachmentColumns into an Attachment.
func scanAttachment(row scanner) (Attachment, error) {
	var a Attachment
	var at int64
	if err := row.Scan(&a.ID, &a.Task, &a.Name, &a.Path, &a.Type, &a.Size, &a.By, &at); err != nil {
		return Attachment{}, err
	}
	a.At = time.Unix(at, 0)
	return a, nil
}

// nameBytes caps attachment filenames below 255 bytes to leave room for deduplication suffixes.
const nameBytes = 200

// safeName strips path prefixes, non-printable runes, and leading dots, truncating to nameBytes.
func safeName(raw string) string {
	parts := strings.Split(strings.ReplaceAll(raw, `\`, "/"), "/")
	var kept strings.Builder
	for _, r := range strings.TrimSpace(parts[len(parts)-1]) {
		if unicode.IsPrint(r) {
			kept.WriteRune(r)
		}
	}
	name := strings.TrimLeft(strings.TrimSpace(kept.String()), ".")
	for len(name) > nameBytes {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(name)
}

// freeName appends a collision counter before the first extension dot on retry attempts.
func freeName(name string, try int) string {
	if try == 0 {
		return name
	}
	stem, rest, dotted := strings.Cut(name, ".")
	if !dotted {
		return fmt.Sprintf("%s (%d)", stem, try)
	}
	return fmt.Sprintf("%s (%d).%s", stem, try, rest)
}

// Attach saves data as a task attachment up to AttachmentLimit bytes under a unique sanitized filename.
func (s *Store) Attach(ctx context.Context, task, name, contentType string, data io.Reader, by string) (Attachment, error) {
	safe := safeName(name)
	if safe == "" {
		return Attachment{}, errors.New("Attachment filename must contain printable characters.")
	}
	if _, err := s.Task(ctx, task); err != nil {
		return Attachment{}, err
	}
	folder := filepath.Join(s.attachments(), task)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return Attachment{}, err
	}
	var path string
	var file *os.File
	for try := 0; file == nil; try++ {
		path = filepath.Join(folder, freeName(safe, try))
		opened, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		switch {
		case err == nil:
			file = opened
		case !errors.Is(err, fs.ErrExist):
			return Attachment{}, err
		}
	}
	// Sniff the initial bytes for MIME type detection if no extension or header specifies one.
	head := make([]byte, 512)
	read, err := io.ReadFull(data, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		file.Close()
		os.Remove(path)
		return Attachment{}, err
	}
	head = head[:read]
	size, err := io.Copy(file, io.LimitReader(io.MultiReader(bytes.NewReader(head), data), AttachmentLimit+1))
	if err == nil {
		err = file.Sync()
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil && size > AttachmentLimit {
		err = ErrTooLarge
	}
	if err != nil {
		os.Remove(path)
		return Attachment{}, err
	}
	kind := cmp.Or(strings.TrimSpace(contentType), mime.TypeByExtension(strings.ToLower(filepath.Ext(safe))))
	if kind == "" {
		kind = http.DetectContentType(head)
	}
	kept := Attachment{Task: task, Name: filepath.Base(path), Path: path, Type: kind, Size: size, By: strings.TrimSpace(by)}
	err = s.write(ctx, func(t *tx) error {
		if _, err := t.task(task); err != nil {
			return err
		}
		added, err := t.Exec(`INSERT INTO task_attachments (task_id, filename, stored_path, content_type, size, uploaded_by, created_at) `+
			`VALUES (?, ?, ?, ?, ?, ?, ?)`, task, kept.Name, kept.Path, kept.Type, kept.Size, kept.By, t.now.Unix())
		if err != nil {
			return err
		}
		if kept.ID, err = added.LastInsertId(); err != nil {
			return err
		}
		kept.At = time.Unix(t.now.Unix(), 0)
		return t.event(task, 0, EventAttached, map[string]any{"filename": kept.Name, "size": kept.Size, "by": kept.By})
	})
	if err != nil {
		os.Remove(path)
		return Attachment{}, err
	}
	return kept, nil
}

// Attachments returns all attachments for task in creation order.
func (s *Store) Attachments(ctx context.Context, task string) ([]Attachment, error) {
	return listed(ctx, s, scanAttachment, `SELECT `+attachmentColumns+` FROM task_attachments WHERE task_id = ? ORDER BY id ASC`, task)
}

// Attachment returns a single attachment by ID.
func (s *Store) Attachment(ctx context.Context, id int64) (Attachment, error) {
	var kept Attachment
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		kept, err = scanAttachment(q.QueryRowContext(ctx, `SELECT `+attachmentColumns+` FROM task_attachments WHERE id = ?`, id))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Attachment{}, noAttachment(id)
	}
	return kept, err
}

// tooLarge is the error refusing an attachment over AttachmentLimit. Its message is built only when read.
type tooLarge struct{}

func (tooLarge) Error() string {
	return "The file exceeds the " + strs.Size(AttachmentLimit) + " attachment limit. Attach a smaller file."
}

// ErrTooLarge refuses an attachment over AttachmentLimit.
var ErrTooLarge error = tooLarge{}

// Stored returns the file behind attachment a for reading. A record whose file, once links are resolved, is not a regular file inside
// the board's attachments folder is refused: only a tampered record could point elsewhere.
func (s *Store) Stored(a Attachment) (string, error) {
	unavailable := fmt.Errorf("The file of attachment %d is unavailable.", a.ID)
	root, err := fsx.Real(s.attachments())
	if err != nil {
		return "", unavailable
	}
	path, err := fsx.Real(a.Path)
	if err != nil || !fsx.Below(path, root) || !fsx.IsFile(path) {
		return "", unavailable
	}
	return path, nil
}

// ErrNoAttachment is matched by the refusal of an attachment ID the board does not have.
var ErrNoAttachment = errors.New("Attachment not found. Run /kanban attachments to list a task's attachments.")

// noAttachment is the refusal of an attachment ID the board does not have.
type noAttachment int64

func (n noAttachment) Error() string {
	return fmt.Sprintf("Attachment %d does not exist. Run /kanban attachments to list a task's attachments.", int64(n))
}

// Is matches ErrNoAttachment.
func (n noAttachment) Is(target error) bool { return target == ErrNoAttachment }

// Detach deletes an attachment record and removes its backing file if unreferenced.
func (s *Store) Detach(ctx context.Context, id int64) (Attachment, error) {
	var kept Attachment
	shared := false
	err := s.write(ctx, func(t *tx) error {
		shared = false
		var err error
		kept, err = scanAttachment(t.QueryRow(`SELECT `+attachmentColumns+` FROM task_attachments WHERE id = ?`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return noAttachment(id)
		}
		if err != nil {
			return err
		}
		if _, err := t.Exec(`DELETE FROM task_attachments WHERE id = ?`, id); err != nil {
			return err
		}
		if err := t.QueryRow(`SELECT EXISTS (SELECT 1 FROM task_attachments WHERE stored_path = ?)`, kept.Path).Scan(&shared); err != nil {
			return err
		}
		return t.event(kept.Task, 0, EventDetached, map[string]any{"filename": kept.Name})
	})
	if err != nil {
		return Attachment{}, err
	}
	// Only delete files managed inside the board's attachments directory.
	if !shared && fsx.Below(kept.Path, s.attachments()) && fsx.IsFile(kept.Path) {
		if err := os.Remove(kept.Path); err != nil {
			log.Warn().Str("path", kept.Path).Err(err).Msg("Failed to delete detached attachment file")
		}
	}
	return kept, nil
}
