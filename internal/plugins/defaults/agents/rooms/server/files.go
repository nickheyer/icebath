package server

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Keeps a file in the room for a message sent next, under the id of the upload, one the store makes for it when empty: the same bytes
// again under that id give the file kept the first time. Kept for the time an upload is, until the message that lists it is written. Of a
// copy, kept here until its home takes it with the message queued for it. room.ErrOwner refuses a room the caller does not own, before any
// byte is kept
func (v *Verbs) Upload(ctx context.Context, from From, upload room.Upload) (room.File, error) {
	if copied, ok, err := v.copyOf(ctx, upload.Room, false); err != nil {
		return room.File{}, err
	} else if ok {
		upload.Room = copied.Room.ID
		return v.store.KeepUpload(ctx, upload)
	}
	if _, err := v.own(ctx, upload.Room, false); err != nil {
		return room.File{}, err
	}
	return v.store.Put(ctx, upload)
}

// The file of a message of the room and its bytes, as whoever reads the room reads them. Of a copy, as its home sent them, otherwise asked
// of the home. room.ErrOwner refuses a room the caller does not own, before any file of it is read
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
