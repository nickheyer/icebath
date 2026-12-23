package backup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/bots/mail"
)

// Shared database path relative to the shared data directory.
const file = "bots/bots.db"

// kept registers the shared bots database with the backup system.
type kept struct {
	store *mail.Store
}

func Register(registry *backup.Registry, store *mail.Store) {
	registry.Register(kept{store: store})
}

func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: file, Shared: true, Kind: backup.State, Database: true, Title: "Bot messages"}}
}

// Check validates that a backup copy of the bots database has the expected schema.
func (kept) Check(ctx context.Context, _ *config.Config, at backup.Kept, path string) string {
	if at.Path != file || !at.Shared {
		return ""
	}
	return mail.Inspect(ctx, path)
}

// Release closes the bots database before a shared restore overwrites it.
func (k kept) Release(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Release()
}

// Restored re-enables opening the bots database after a restore completes.
func (k kept) Restored(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Reopen()
}

// Count returns the number of messages stored in the bots database.
func (kept) Count(ctx context.Context, at backup.Kept, path string) (int64, string, bool) {
	if at.Path != file || !at.Shared {
		return 0, "", false
	}
	n, err := mail.Tally(ctx, path)
	if err != nil {
		return 0, "", false
	}
	return n, "messages", true
}
