package backup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the checkpoint directory for profile backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: "checkpoints", Title: "File checkpoints"}}
}

// Hold takes the checkpoint store lock of cfg's profile while a backup copies the checkpoint folder or a restore puts it back: the
// folder is one git repository, whose references must name objects it holds.
func (kept) Hold(ctx context.Context, cfg *config.Config, _ backup.Kept) (func(), error) {
	return checkpoints.Hold(ctx, cfg)
}
