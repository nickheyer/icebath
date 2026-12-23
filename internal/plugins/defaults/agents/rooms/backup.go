package rooms

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

type kept struct {
	store *room.Store
}

func registerBackup(registry *backup.Registry, store *room.Store) {
	registry.Register(kept{store: store})
}

// Keeps returns shared rooms database and attachment directories included in backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "rooms", Shared: true, Kind: backup.State, Database: true, Title: "Rooms"},
		{Path: "rooms/files", Shared: true, Title: "Room files"},
		{Path: "rooms/guests", Shared: true, Title: "Room guest files"},
	}
}

// Release unloads the shared rooms database before restoring shared state.
func (k kept) Release(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Unload()
}

// Restored unloads the rooms database so the restored state is loaded on next access.
func (k kept) Restored(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Unload()
}
