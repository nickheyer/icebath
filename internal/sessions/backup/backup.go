package backup

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

type kept struct {
	sessions *sessions.Sessions
}

// restoreInstance names the epoch a process begins on a session database a restore wrote over, for a reader of the epochs such as the
// doctor report
const restoreInstance = "restore"

func Register(host *backup.Backup, s *sessions.Sessions) {
	host.Register(kept{sessions: s})
}

// The sessions the profile exported, and the messages a store could not save, set aside in the folder every profile shares for a person
// to bring back
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "exports", Title: "Session exports"},
		{Path: "sessions", Shared: true, Kind: backup.State, Title: "Messages set aside"},
	}
}

// The session stores let go of their files before a restore writes over them, wherever the settings keep them
func (k kept) Release(backup.Scope) error {
	return k.sessions.LetGo()
}

// The session stores open their files as the restore left them on their next use, those of this icebath and of every other one. Where the
// restore wrote over what every profile shares, which holds the session database, a store whose restored file still holds a live epoch of
// this process begins a new one, which takes that epoch over: the turns the copy shows started in it settle as cut short, and no write of
// a turn from before the restore lands under it. A store whose file holds none begins one at the next write that needs it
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
