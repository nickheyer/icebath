package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mediacache"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The media the profile keeps: what people sent in chats and the API, what its voices spoke, and the screenshots its tools took, each
// restored with the sessions that name them
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: mediacache.Images, Title: "Media"},
		{Path: mediacache.Sounds, Title: "Media"},
		{Path: mediacache.Videos, Title: "Media"},
		{Path: mediacache.Documents, Title: "Media"},
		{Path: mediacache.Screenshots, Title: "Screenshots"},
	}
}
