package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the tokenizers downloaded into the shared profile folder from every backup: they are downloaded again when a model
// needs a tokenizer, and checked against their publishers' digests
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "cache/tokenizers", Shared: true, Kind: backup.Never, Title: "Tokenizers"}}
}
