package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The tokenizers downloaded into the folder every profile shares, which no backup holds: they are downloaded again when a model needs
// one, checked against the digests their publishers give
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "cache/tokenizers", Shared: true, Kind: backup.Never, Title: "Tokenizers"}}
}
