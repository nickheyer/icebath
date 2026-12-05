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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Columns of attachments in the order scanAttachment reads them
const attachmentColumns = "id, task_id, filename, stored_path, content_type, size, uploaded_by, created_at"

// Attachment of a row read with attachmentColumns
func scanAttachment(row scanner) (Attachment, error) {
	var a Attachment
	var at int64
	if err := row.Scan(&a.ID, &a.Task, &a.Name, &a.Path, &a.Type, &a.Size, &a.By, &at); err != nil {
		return Attachment{}, err
	}
	a.At = time.Unix(at, 0)
	return a, nil
}

// nameBytes keeps an attachment's file name under the 255 byte file name limit of most file systems, with room for the number freeName
// adds to a later copy. A file name can't be split, so a longer one is cut at the limit.
const nameBytes = 200

// safeName gives an attachment's stored name: the last part of the given name, without unprintable characters and leading dots, cut to
// nameBytes on a character boundary. It is empty when the name has no printable characters.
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

// The name, or for a later try the name numbered before its first dot, such as notes (2).tar.gz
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

// Keeps the bytes as an attachment of the task under a safe name of its own, at most AttachmentLimit
func (s *Store) Attach(ctx context.Context, task, name, contentType string, data io.Reader, by string) (Attachment, error) {
	safe := safeName(name)
	if safe == "" {
		return Attachment{}, errors.New("An attachment needs a file name with something printable in it.")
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
	// The first bytes tell the kind of a file whose name does not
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
		err = fmt.Errorf("The file is over the %s attachment limit.", strs.Size(AttachmentLimit))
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

// Files kept with the task, oldest first
func (s *Store) Attachments(ctx context.Context, task string) ([]Attachment, error) {
	return listed(ctx, s, scanAttachment, `SELECT `+attachmentColumns+` FROM task_attachments WHERE task_id = ? ORDER BY id ASC`, task)
}

// Attachment of the id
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

// Refusal of an attachment id that is not on the board
func noAttachment(id int64) error {
	return fmt.Errorf("There is no attachment %d on the board. /kanban attachments lists a task's attachments.", id)
}

// Removes the attachment, and its file once nothing else keeps it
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
	// Only a file the board keeps is removed, whatever path the row names
	if !shared && fsx.Below(kept.Path, s.attachments()) && fsx.IsFile(kept.Path) {
		if err := os.Remove(kept.Path); err != nil {
			log.Warn().Str("path", kept.Path).Err(err).Msg("A removed attachment's file could not be deleted")
		}
	}
	return kept, nil
}
