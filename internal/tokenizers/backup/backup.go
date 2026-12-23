package backup

import (
	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps excludes the shared tokenizer cache from backups because files can be re-downloaded and checksum-verified.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "cache/tokenizers", Shared: true, Kind: backup.Never, Title: "Tokenizers"}}
}
