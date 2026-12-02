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

// What the files of a message and of a reply may be
const (
	// Most bytes of one file of a room
	MaxFileBytes = 15_000_000
	// Most files one message or one reply carries, and most bytes they take together
	MaxMessageFiles = 8
	MaxMessageBytes = 25_000_000
	// Most files a member is handed for one reply, of every message it has not seen, and most bytes they take together
	MaxTaskFiles = 16
	MaxTaskBytes = 50_000_000
	// Most characters of the name of a file and of its type
	maxFileName = 255
	maxFileType = 127
)

// How long the files of a room are still kept once it was disbanded, so one that is being read as the room goes is read to its end
const DisbandedGrace = 15 * time.Minute

// Kinds of file a room keeps
const (
	FileImage = "image"
	FilePDF   = "pdf"
	FileOther = "file"
)

// What the id of a file of a room is: att_ and thirty-two lower case hex digits
var fileID = regexp.MustCompile(`^att_[0-9a-f]{32}$`)

// What the type of a file is: a media type in lower case, such as image/png
var fileType = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)

// One file of a message as its event lists it: what the room keeps it as
type File struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	Size int64  `json:"size"`
	Mime string `json:"mime"`
}

// One file a member is handed for a reply: the file, and the event of the message it came with
type Bound struct {
	File
	Event string `json:"event"`
}

// Refusal of a file that is not listed as the room keeps it: its id, its kind and type agreeing, a bare name, a size within the most one
// file takes
func (f File) Check() error {
	name := strings.TrimSpace(f.Name)
	switch {
	case !fileID.MatchString(f.ID):
		return refuse(causeFile, "A file of a message is named by the id the room gave it as it was uploaded, and %q is none.", f.ID)
	case f.Kind != FileImage && f.Kind != FilePDF && f.Kind != FileOther:
		return refuse(causeFile, "The file %s is listed as a kind the room does not keep. A file is an image, a pdf or a file.", f.Name)
	case f.Size <= 0 || f.Size > MaxFileBytes:
		return refuse(causeFile, "The file %s is empty or over the %d bytes one file of a room may take.", f.Name, MaxFileBytes)
	case utf8.RuneCountInString(f.Mime) > maxFileType || !fileType.MatchString(f.Mime):
		return refuse(causeFile, "The file %s is listed with a type that is no media type in lower case, such as image/png.", f.Name)
	case f.Kind == FileImage && !strings.HasPrefix(f.Mime, "image/"):
		return refuse(causeFile, "The file %s is listed as an image, so its type starts with image/.", f.Name)
	case f.Kind == FilePDF && f.Mime != "application/pdf":
		return refuse(causeFile, "The file %s is listed as a pdf, so its type is application/pdf.", f.Name)
	case name != f.Name || name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxFileName || name == "." ||
		name == ".." || strings.ContainsAny(name, "/\\\x00\n\r"):
		return refuse(causeFile, "A file of a message is listed by a bare name of up to %d characters, with no folder before it.", maxFileName)
	}
	return nil
}

// Refusal of the files of one message that are not what a message may carry: each well listed and listed once, no more of them and no
// more bytes than one message takes
func checkFiles(files []File) error {
	if len(files) > MaxMessageFiles {
		return refuse(causeFile, "A message carries %d files at most.", MaxMessageFiles)
	}
	seen := map[string]bool{}
	var total int64
	for _, listed := range files {
		if err := listed.Check(); err != nil {
			return err
		}
		if seen[listed.ID] {
			return refuse(causeFile, "The file %s is listed twice in one message.", listed.Name)
		}
		seen[listed.ID] = true
		total += listed.Size
	}
	if total > MaxMessageBytes {
		return refuse(causeFile, "The files of one message take %d bytes at most together.", MaxMessageBytes)
	}
	return nil
}

// Refusal of the files a member is handed for one reply that are not what a task may carry: each well listed, listed once and bound to
// the event it came with, no more of them and no more bytes than one reply is handed
func checkBound(files []Bound) error {
	if len(files) > MaxTaskFiles {
		return refuse(causeFile, "A member is handed %d files at most for one reply.", MaxTaskFiles)
	}
	seen := map[string]bool{}
	var total int64
	for _, bound := range files {
		if err := bound.File.Check(); err != nil {
			return err
		}
		if err := exact(bound.Event, "id of the event a file came with"); err != nil {
			return err
		}
		if seen[bound.ID] {
			return refuse(causeFile, "The file %s is handed twice for one reply.", bound.Name)
		}
		seen[bound.ID] = true
		total += bound.Size
	}
	if total > MaxTaskBytes {
		return refuse(causeFile, "The files a member is handed for one reply take %d bytes at most together.", MaxTaskBytes)
	}
	return nil
}

// Keeps the files of a message for good as its event is written: each must be committed to this event of this room, shown to whoever
// reads the room and as the message lists it; ErrFiles for one that is not. A file that is still kept when its event is written is
// kept whatever its time, as the event of a reply may be written long after the reply ended: whether a file past its time goes is the
// sweep's to decide, never this write's
func (t *tx) retain(ctx context.Context, room, event string, files []File) error {
	for _, listed := range files {
		var owner, state, kind, name, mime string
		var bound sql.NullString
		var shown, size int64
		err := t.QueryRowContext(ctx, `SELECT room_id, event_id, state, shown, kind, name, size, mime FROM attachments WHERE id = ?`,
			listed.ID).Scan(&owner, &bound, &state, &shown, &kind, &name, &size, &mime)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return refuse(causeFiles, "The file %s is not kept in the room. Attach it again, then send the message again.", listed.Name)
		case err != nil:
			return err
		case owner != room || !bound.Valid || bound.String != event || state != "committed" || shown != 1:
			return refuse(causeFiles, "The file %s is no longer held for this message. Attach it again, then send the message again.",
				listed.Name)
		case kind != listed.Kind || name != listed.Name || size != listed.Size || mime != listed.Mime:
			return refuse(causeFiles, "The file %s is not what the room keeps under its id. Attach it again, then send the message again.",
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

// Has the files kept with the messages of the disbanded rooms named go once the grace after their room was disbanded is over. A file
// that is not part of a message yet goes by the time it was uploaded with
func (t *tx) forsake(ctx context.Context, rooms ...any) error {
	args := append([]any{DisbandedGrace.Milliseconds(), t.stamp()}, rooms...)
	_, err := t.ExecContext(ctx, `UPDATE attachments SET state = 'disbanded', expires_at = (SELECT r.disbanded_at + ? FROM rooms r WHERE `+
		`r.id = attachments.room_id), updated_at = ? WHERE state = 'committed' AND room_id IN (`+marks(len(rooms))+`) AND EXISTS (SELECT 1 `+
		`FROM rooms r WHERE r.id = attachments.room_id AND r.disbanded_at IS NOT NULL)`, args...)
	return err
}
