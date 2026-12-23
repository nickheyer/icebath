package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	roomsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/policy"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Upload stores a file in the room for an upcoming message under the upload ID, generated when empty. A second upload under the same ID
// with the same file returns the stored file. The store checks the file: its size against the per-file limit and the room limits for
// pending uploads, its media type from its content, and its name, reduced to its last path element. The file lands under a stored ID,
// never under its name. A copied room keeps the upload here until its message goes to the host. It returns room.ErrOwner when the
// caller does not own the room.
func (v *Verbs) Upload(ctx context.Context, from From, upload room.Upload) (room.File, error) {
	if upload.ID = strings.TrimSpace(upload.ID); upload.ID == "" {
		upload.ID = "upload-" + strs.Random(16)
	}
	if copied, ok, err := v.copyOf(ctx, upload.Room, false); err != nil {
		return room.File{}, err
	} else if ok {
		upload.Room = copied.Room.ID
		return v.store.KeepUpload(ctx, upload)
	}
	found, err := v.own(ctx, upload.Room, false)
	if err != nil {
		return room.File{}, err
	}
	upload.Room = found.ID
	return v.store.Put(ctx, upload)
}

// Uploads returns the pending uploads in a room, newest first.
func (v *Verbs) Uploads(ctx context.Context, from From, id string, disbanded bool) ([]room.Staged, error) {
	if copied, ok, err := v.copyOf(ctx, id, disbanded); err != nil {
		return nil, err
	} else if ok {
		return v.store.StagedCopies(ctx, copied.Room.ID)
	}
	found, err := v.store.Room(ctx, id, disbanded)
	if err != nil {
		return nil, err
	}
	if err := v.admits(ctx, found); err != nil {
		return nil, err
	}
	return v.store.Staged(ctx, found.ID)
}

// Withdraw deletes a room upload stored under upload while it waits for a message, and returns its file. It reports false when the
// upload is already gone, and refuses an upload a message took.
func (v *Verbs) Withdraw(ctx context.Context, from From, id, upload string) (room.File, bool, error) {
	upload = strings.TrimSpace(upload)
	if upload == "" {
		return room.File{}, false, refuse(room.ErrInvalid, "Give the upload ID to withdraw. Run /rooms uploads <room> to list uploads.")
	}
	if copied, ok, err := v.copyOf(ctx, id, false); err != nil {
		return room.File{}, false, err
	} else if ok {
		return v.store.WithdrawCopy(ctx, copied.Room.ID, upload)
	}
	found, err := v.own(ctx, id, false)
	if err != nil {
		return room.File{}, false, err
	}
	return v.store.Withdraw(ctx, found.ID, upload)
}

// Download retrieves a message file and its bytes from the room, or fetches them from the host for a replica.
// Returns room.ErrOwner if the caller does not own the room.
func (v *Verbs) Download(ctx context.Context, from From, id, file string) (room.File, []byte, error) {
	if copied, ok, err := v.copyOf(ctx, id, true); err != nil {
		return room.File{}, nil, err
	} else if ok {
		return v.downloadCopy(ctx, copied, strings.TrimSpace(file))
	}
	found, err := v.store.Room(ctx, id, true)
	if err != nil {
		return room.File{}, nil, err
	}
	if err := v.admits(ctx, found); err != nil {
		return room.File{}, nil, err
	}
	return v.store.Fetch(ctx, found.ID, strings.TrimSpace(file), "")
}

// Carried is a file a room message or reply carries, with its place in the log.
type Carried struct {
	room.File
	// Carrying event sequence number and ID.
	Seq   int64
	Event string
	// Author and time of the carrying event.
	Actor room.Actor
	At    time.Time
	// Recipient member IDs, empty when every member got the file.
	To []string
}

// Files returns about limit files that room messages and replies carry, newest first, from events before the sequence number before
// (every event when 0). A page ends between two events, so an event with more files than limit makes a whole page alone. It also returns
// the before for the next page, and whether earlier events may carry more files.
func (v *Verbs) Files(ctx context.Context, from From, id string, before int64, limit int, disbanded bool) ([]Carried, int64, bool, error) {
	if limit == 0 {
		limit = room.PageLimit
	}
	if limit < 1 || limit > room.PageLimit {
		return nil, 0, false, refuse(room.ErrInvalid, "A file page holds 1 to %d files.", room.PageLimit)
	}
	if before < 0 {
		return nil, 0, false, refuse(room.ErrInvalid, "The file cursor cannot be negative.")
	}
	newest, err := v.Log(ctx, from, id, 0, 1, true, disbanded)
	if err != nil {
		return nil, 0, false, err
	}
	end := newest.Latest + 1
	if before > 0 && before < end {
		end = before
	}
	var out []Carried
	for end > 1 {
		start := max(0, end-1-room.PageLimit)
		// Large events shorten a log page, so the window between start and end comes in forward pages until the read reaches end.
		var window []room.Event
		for after := start; after < end-1; {
			page, err := v.Log(ctx, from, id, after, int(end-1-after), false, disbanded)
			if err != nil {
				return nil, 0, false, err
			}
			if len(page.Events) == 0 || page.Cursor <= after {
				break
			}
			window = append(window, page.Events...)
			after = page.Cursor
		}
		for i := len(window) - 1; i >= 0; i-- {
			event := window[i]
			carried := carriedBy(event)
			switch {
			case event.Seq >= end || len(carried) == 0:
				continue
			case len(out) > 0 && len(out)+len(carried) > limit:
				return out, event.Seq + 1, true, nil
			}
			out = append(out, carried...)
		}
		end = start + 1
	}
	return out, 0, false, nil
}

// filesShown is the default number of files /rooms files lists.
const filesShown = 20

// filed handles /rooms files: the newest files room messages and replies carry, up to count (default filesShown).
func (v *Verbs) filed(c *call) (string, error) {
	words, count, counted := c.Words, filesShown, false
	if n := len(words); n > 1 {
		if asked, err := strconv.Atoi(words[n-1]); err == nil {
			words, count, counted = words[:n-1], asked, true
		}
	}
	if len(words) == 0 {
		return "", c.Wrong(fmt.Sprintf("Specify a room ID or name and an optional file count (default %d).", filesShown))
	}
	found, err := v.pick(c.ctx, strings.Join(words, " "), true)
	// When splitting off the count finds no room, a room name that ends with a number is the whole argument.
	if counted && errors.Is(err, room.ErrNoRoom) {
		if whole, failed := v.pick(c.ctx, strings.Join(c.Words, " "), true); failed == nil {
			found, count, err = whole, filesShown, nil
		}
	}
	if err != nil {
		return "", err
	}
	if count < 1 || count > room.PageLimit {
		return "", c.Wrong(fmt.Sprintf("File count must be between 1 and %d (got %d).", room.PageLimit, count))
	}
	carried, _, more, err := v.Files(c.ctx, c.from, found.ID, 0, count, true)
	if err != nil {
		return "", err
	}
	if len(carried) == 0 {
		return "No message in " + found.Name + " carries a file.", nil
	}
	lines := []string{"Files in " + found.Name + ", newest first:"}
	for _, file := range carried {
		line := fmt.Sprintf("• %s (%s, %s) from %s at %s, file %s", file.Name, strs.Bytes(file.Size), file.Mime,
			cmp.Or(file.Actor.Name, memberOf(found, file.Actor.ID), "you"), when(file.At), file.ID)
		if len(file.To) > 0 {
			names := make([]string, len(file.To))
			for i, id := range file.To {
				names[i] = memberOf(found, id)
			}
			line += ", for " + strs.And(names)
		}
		lines = append(lines, line)
	}
	if more {
		lines = append(lines, fmt.Sprintf("Earlier messages carry more files. Run /rooms files %s %d to list more.", found.ID,
			min(room.PageLimit, count*2)))
	}
	return strings.Join(lines, "\n"), nil
}

// staged handles /rooms uploads: the pending uploads in a room.
func (v *Verbs) staged(c *call) (string, error) {
	found, err := v.target(c, false)
	if err != nil {
		return "", err
	}
	kept, err := v.Uploads(c.ctx, c.from, found.ID, false)
	if err != nil {
		return "", err
	}
	if len(kept) == 0 {
		return "No upload waits for a message in " + found.Name + ".", nil
	}
	lines := []string{"Uploads waiting for a message in " + found.Name + ", newest first:"}
	for _, upload := range kept {
		line := fmt.Sprintf("• %s (%s, %s), upload %s, file %s, uploaded %s", upload.Name, strs.Bytes(upload.Size), upload.Mime,
			upload.Upload, upload.ID, when(upload.Uploaded))
		if !upload.Expires.IsZero() {
			line += ", deleted at " + when(upload.Expires) + " unless sent"
		}
		lines = append(lines, line)
	}
	lines = append(lines, fmt.Sprintf("A message from your icebath client sends them. /rooms withdraw %s <upload> deletes an upload.",
		found.ID))
	return strings.Join(lines, "\n"), nil
}

// withdrawn handles /rooms withdraw: it deletes an upload that waits for a message.
func (v *Verbs) withdrawn(c *call) (string, error) {
	if len(c.Words) != 2 {
		return "", c.Wrong("Specify the room and the upload ID. Run /rooms uploads <room> to list uploads.")
	}
	found, err := v.pick(c.ctx, c.Words[0], false)
	if err != nil {
		return "", err
	}
	gone, existed, err := v.Withdraw(c.ctx, c.from, found.ID, c.Words[1])
	if err != nil {
		return "", err
	}
	if !existed {
		return fmt.Sprintf("No upload %s waits for a message in %s.", strs.Typed(c.Words[1]), found.Name), nil
	}
	return fmt.Sprintf("Withdrew %s (%s) from %s.", gone.Name, strs.Bytes(gone.Size), found.Name), nil
}

// limited handles /rooms limits: the room limits here and the local profiles for new room seats.
func (v *Verbs) limited(c *call) (string, error) {
	if len(c.Words) > 0 {
		return "", c.Wrong("/rooms limits takes no arguments.")
	}
	limits, err := v.Capabilities(c.ctx, c.from)
	if err != nil {
		return "", err
	}
	profiles := "none"
	if len(limits.Profiles) > 0 {
		profiles = strs.And(limits.Profiles)
	}
	lines := []string{
		"Room limits here:",
		fmt.Sprintf("• Members: %d to %d. A handle uses up to %d letters, digits, dots, dashes, underscores, or colons, starting with a "+
			"letter or digit. @%s address every member.", limits.LeastMembers, limits.MostMembers, policy.MaxID,
			strings.Join(policy.Reserved(), " and @")),
		fmt.Sprintf("• Discussions pause after %s (%s) or %s (%s), and each discussion continues up to %d times.",
			strs.Count(limits.Rounds, "round"), roomsconfig.MaxRounds, strs.Count(limits.Messages, "reply"), roomsconfig.MaxMessages,
			room.MaxContinues),
		fmt.Sprintf("• Files: up to %s each, and up to %s and %s on one message.", strs.Bytes(room.MaxFileBytes),
			strs.Count(room.MaxMessageFiles, "file"), strs.Bytes(room.MaxMessageBytes)),
		fmt.Sprintf("• Uploads waiting for a message: up to %s and %s in a room, deleted after %s.", strs.Count(room.MaxUploads, "file"),
			strs.Bytes(room.MaxUploadBytes), strs.Count(int(room.UploadTTL/time.Minute), "minute")),
		"• Profiles a new room can seat: " + profiles + ".",
	}
	if limits.Driver {
		lines = append(lines, "• This icebath runs member replies for the rooms it hosts.")
	} else {
		lines = append(lines, "• The rooms service is not running, so member replies wait. Start it with /services up rooms.")
	}
	if told := limits.Link.Advice(); told != "" {
		lines = append(lines, "• "+told)
	} else {
		lines = append(lines, "• Rooms on other icebaths can seat profile "+limits.Link.Policy.Profile+" at "+limits.Link.URL+".")
	}
	return strings.Join(lines, "\n"), nil
}

// carriedBy returns the files a message or reply event carries, in event order.
func carriedBy(event room.Event) []Carried {
	var files []room.File
	var to []string
	switch payload := event.Payload.(type) {
	case room.Message:
		files = payload.Files
	case room.Reply:
		files, to = payload.Files, payload.To
	}
	out := make([]Carried, len(files))
	for i, file := range files {
		out[i] = Carried{File: file, Seq: event.Seq, Event: event.ID, Actor: event.Actor, At: event.At, To: to}
	}
	return out
}
