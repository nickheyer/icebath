package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the media cache and screenshot paths backed up and restored with sessions.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: mediacache.Images, Title: "Media"},
		{Path: mediacache.Sounds, Title: "Media"},
		{Path: mediacache.Videos, Title: "Media"},
		{Path: mediacache.Documents, Title: "Media"},
		{Path: mediacache.Screenshots, Title: "Screenshots"},
	}
}
