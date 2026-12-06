package googlemeet

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The calls of the profile: transcripts, summaries and how each went are kept as data. The bot's own browser, which holds its Google
// sign-in, as a secret. The call wanted now, the locks and the calls followed on peers never, as they stand for a moment of this computer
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
