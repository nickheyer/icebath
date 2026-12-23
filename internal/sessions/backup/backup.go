package backup

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

type kept struct {
	sessions *sessions.Sessions
}

// restoreInstance identifies the epoch begun on a restored session database for diagnostics.
const restoreInstance = "restore"

func Register(host *backup.Backup, s *sessions.Sessions) {
	host.Register(kept{sessions: s})
}

// Keeps registers exported sessions and set-aside messages in the backup scope. Session exports clients uploaded for a restore live an
// hour at most, so no backup keeps them.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: sessions.UploadsFolder, Shared: true, Kind: backup.Never},
		{Path: "exports", Title: "Session exports"},
		{Path: "set-aside", Shared: true, Kind: backup.State, Title: "Set-aside messages"},
	}
}

// Release closes session store handles before a restore overwrites the database files.
func (k kept) Release(backup.Scope) error {
	return k.sessions.LetGo()
}

// Restored releases open handles after a restore and, on shared database restores, begins a new epoch for stores that still
// have a live epoch for this process so pre-restore turns cannot write under it.
func (k kept) Restored(scope backup.Scope) error {
	if err := k.sessions.LetGo(); err != nil || !scope.Shared {
		return err
	}
	ctx := context.Background()
	var errs []error
	for _, store := range k.sessions.Stores() {
		if !store.Capabilities().Fences {
			continue
		}
		epochs := store.Epochs()
		if _, held, err := epochs.CurrentEpoch(ctx); err != nil || !held {
			errs = append(errs, err)
			continue
		}
		if _, err := epochs.BeginEpoch(ctx, restoreInstance); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
