package backup

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/bots/mail"
)

// Path of the file of the bots below the folder every profile shares
const file = "bots/bots.db"

// What the bots keep on disk: one file every profile shares, of the messages between the bots and the pauses of their loop guards, which
// every backup holds, checked and counted as a backup takes it, and let go of while a restore writes over it
type kept struct {
	store *mail.Store
}

func Register(registry *backup.Registry, store *mail.Store) {
	registry.Register(kept{store: store})
}

func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: file, Shared: true, Kind: backup.State, Database: true, Title: "Messages of the bots"}}
}

// Why the file at the path can't be used as the file of the bots, empty when it can
func (kept) Check(ctx context.Context, _ *config.Config, at backup.Kept, path string) string {
	if at.Path != file || !at.Shared {
		return ""
	}
	return mail.Inspect(ctx, path)
}

// Closes the file of the bots before a restore of what every profile shares writes over it
func (k kept) Release(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Release()
}

// Opens the file of the bots anew the next time it is needed, once a restore wrote over it
func (k kept) Restored(scope backup.Scope) error {
	if !scope.Shared {
		return nil
	}
	return k.store.Reopen()
}

// How many messages the file at the path holds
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
