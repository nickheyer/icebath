package room

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Room attachment size, count, and metadata limits.
const (
	// MaxFileBytes caps the byte size of one room attachment.
	MaxFileBytes = 15_000_000
	// MaxMessageFiles and MaxMessageBytes cap attachments on one message or reply.
	MaxMessageFiles = 8
	MaxMessageBytes = 25_000_000
	// MaxTaskFiles and MaxTaskBytes cap attachments passed to a member for one reply task.
	MaxTaskFiles = 16
	MaxTaskBytes = 50_000_000
	// maxFileName and maxFileType cap filename and MIME type rune lengths.
	maxFileName = 255
	maxFileType = 127
)

// DisbandedGrace keeps files of disbanded rooms readable long enough for active downloads to finish.
const DisbandedGrace = 15 * time.Minute

// Room attachment kinds.
const (
	FileImage = "image"
	FilePDF   = "pdf"
	FileOther = "file"
)

// fileID matches valid room attachment IDs (`att_` plus 32 lowercase hex digits).
var fileID = regexp.MustCompile(`^att_[0-9a-f]{32}$`)

// fileType matches valid lowercase media types (e.g., `image/png`).
var fileType = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)

// File describes a file attachment recorded on a room message or reply event.
type File struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mime string `json:"mime"`
}

// Bound pairs a File with the message event ID that attached it.
type Bound struct {
	File
	Event string `json:"event"`
}

// Check validates attachment ID, kind, byte size, MIME type, and basename rules.
func (f File) Check() error {
	name := strings.TrimSpace(f.Name)
	switch {
	case !fileID.MatchString(f.ID):
		return refuse(causeFile, "%q is not a valid room file ID. Use the ID returned by the upload.", f.ID)
	case f.Kind != FileImage && f.Kind != FilePDF && f.Kind != FileOther:
		return refuse(causeFile, "File %s has unsupported kind %q (expected image, pdf, or file).", f.Name, f.Kind)
	case f.Size <= 0 || f.Size > MaxFileBytes:
		return refuse(causeFile, "File %s is empty or exceeds the %d-byte limit per file.", f.Name, MaxFileBytes)
	case utf8.RuneCountInString(f.Mime) > maxFileType || !fileType.MatchString(f.Mime):
		return refuse(causeFile, "File %s requires a lowercase media type such as image/png.", f.Name)
	case f.Kind == FileImage && !strings.HasPrefix(f.Mime, "image/"):
		return refuse(causeFile, "Image file %s must use an image/* media type.", f.Name)
	case f.Kind == FilePDF && f.Mime != "application/pdf":
		return refuse(causeFile, "PDF file %s must use media type application/pdf.", f.Name)
	case name != f.Name || name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxFileName || name == "." ||
		name == ".." || strings.ContainsAny(name, "/\\\x00\n\r"):
		return refuse(causeFile, "Attachment name must be a non-empty filename up to %d characters with no path separators.", maxFileName)
	}
	return nil
}

// checkFiles validates the attachment list attached to a single message or reply.
func checkFiles(files []File) error {
	if len(files) > MaxMessageFiles {
		return refuse(causeFile, "A message can have at most %d files.", MaxMessageFiles)
	}
	seen := map[string]bool{}
	var total int64
	for _, listed := range files {
		if err := listed.Check(); err != nil {
			return err
		}
		if seen[listed.ID] {
			return refuse(causeFile, "File %s is listed twice in the same message.", listed.Name)
		}
		seen[listed.ID] = true
		total += listed.Size
	}
	if total > MaxMessageBytes {
		return refuse(causeFile, "Attachments on one message cannot exceed %d bytes total.", MaxMessageBytes)
	}
	return nil
}

// checkBound validates the bound attachment list passed to a member reply task.
func checkBound(files []Bound) error {
	if len(files) > MaxTaskFiles {
		return refuse(causeFile, "A reply task can include at most %d files.", MaxTaskFiles)
	}
	seen := map[string]bool{}
	var total int64
	for _, bound := range files {
		if err := bound.File.Check(); err != nil {
			return err
		}
		if err := exact(bound.Event, "file event id"); err != nil {
			return err
		}
		if seen[bound.ID] {
			return refuse(causeFile, "File %s is listed twice in the same reply task.", bound.Name)
		}
		seen[bound.ID] = true
		total += bound.Size
	}
	if total > MaxTaskBytes {
		return refuse(causeFile, "Attachments for one reply task cannot exceed %d bytes total.", MaxTaskBytes)
	}
	return nil
}

// retain verifies each listed attachment is committed to this room and event and clears its expiry.
// Returns ErrFiles if any attachment is missing, detached, hidden, or mismatched.
func (t *tx) retain(ctx context.Context, room, event string, files []File) error {
	for _, listed := range files {
		var owner, state, kind, name, mime string
		var bound sql.NullString
		var shown, size int64
		err := t.QueryRowContext(ctx, `SELECT room_id, event_id, state, shown, kind, name, size, mime FROM attachments WHERE id = ?`,
			listed.ID).Scan(&owner, &bound, &state, &shown, &kind, &name, &size, &mime)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return refuse(causeFiles, "File %s is missing from the room. Reattach it and resend the message.", listed.Name)
		case err != nil:
			return err
		case owner != room || !bound.Valid || bound.String != event || state != "committed" || shown != 1:
			return refuse(causeFiles, "File %s is not bound to this message. Reattach it and resend the message.",
				listed.Name)
		case kind != listed.Kind || name != listed.Name || size != listed.Size || mime != listed.Mime:
			return refuse(causeFiles, "File %s does not match the stored attachment metadata. Reattach it and resend the message.",
				listed.Name)
		}
	}
	for _, listed := range files {
		if _, err := t.ExecContext(ctx, `UPDATE attachments SET expires_at = NULL, updated_at = ? WHERE id = ?`, t.stamp(),
			listed.ID); err != nil {
			return err
		}
	}
	return nil
}

// forsake marks committed attachments in disbanded rooms for expiration after DisbandedGrace.
func (t *tx) forsake(ctx context.Context, rooms ...any) error {
	args := append([]any{DisbandedGrace.Milliseconds(), t.stamp()}, rooms...)
	_, err := t.ExecContext(ctx, `UPDATE attachments SET state = 'disbanded', expires_at = (SELECT r.disbanded_at + ? FROM rooms r WHERE `+
		`r.id = attachments.room_id), updated_at = ? WHERE state = 'committed' AND room_id IN (`+marks(len(rooms))+`) AND EXISTS (SELECT 1 `+
		`FROM rooms r WHERE r.id = attachments.room_id AND r.disbanded_at IS NOT NULL)`, args...)
	return err
}
