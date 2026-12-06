package rooms

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

type kept struct {
	store *room.Store
}

func registerBackup(registry *backup.Registry, store *room.Store) {
	registry.Register(kept{store: store})
}

// The rooms every profile shares, their members and logs in one file, and the files their messages carried
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "rooms", Shared: true, Kind: backup.State, Database: true, Title: "Rooms"},
		{Path: "rooms/files", Shared: true, Title: "Room files"},
		{Path: "rooms/guests", Shared: true, Title: "Room guest files"},
	}
}

// The file of the rooms is let go of before a restore writes over what every profile shares
func (k kept) Release(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Unload()
}

// The file of the rooms opens as the restore left it on its next use, in this icebath and every other one
func (k kept) Restored(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Unload()
}
