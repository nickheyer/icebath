package server

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Upload stores a file in the room for an upcoming message under the upload ID (generated if empty); duplicate IDs reuse the stored file.
// For replicas, keeps the upload locally until synced with the host. Returns room.ErrOwner if the caller does not own the room.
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
