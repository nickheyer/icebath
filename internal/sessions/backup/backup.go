package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

type kept struct {
	sessions *sessions.Sessions
}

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

// The session stores open their files as the restore left them on their next use, those of this icebath and of every other one
func (k kept) Restored(backup.Scope) error {
	return k.sessions.LetGo()
}
