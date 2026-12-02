package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The record of what the profile brought in from other agent programs, which brings a source in again and takes an import back, and what
// each import kept for the person: its account and the settings with no place here
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: profile.ImportRecord, Kind: backup.State},
		{Path: "migrate", Kind: backup.Data, Title: "Imported setups"},
	}
}
