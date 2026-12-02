package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// What the HTTP API keeps of the profile: the sessions the conversations of programs go on in and the answers a later request goes on
// from; the answers kept a day for a request sent again are of the moment
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "api/state.json", Kind: backup.State, Title: "Conversations of the API"},
		{Path: "api/responses", Title: "Conversations of the API"},
		{Path: "api/replays", Kind: backup.Never},
	}
}
