package googlemeet

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// Keeps classifies Google Meet profile files for backup: call transcripts as data, browser sign-in state as secrets, and transient state as excluded.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "meet/calls", Kind: backup.Data, Title: "Meeting transcripts"},
		{Path: "meet/browser", Kind: backup.Secret, Title: "Google Meet sign-in"},
		{Path: "meet/signed.json", Kind: backup.Data},
		{Path: "meet/active.json", Kind: backup.Never},
		{Path: "meet/bot.lock", Kind: backup.Never},
		{Path: "meet/peers", Kind: backup.Never},
	}
}
