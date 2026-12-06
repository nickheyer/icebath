package llamacpp

import (
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type kept struct {
	engine *engine.Engine
}

func registerBackup(registry *backup.Registry, e *engine.Engine) {
	registry.Register(kept{engine: e})
}

// The record of the models downloaded, which builds of which models from where, kept by every backup. The models themselves never, as
// they are downloaded again and run to many gigabytes, nor what the server of this computer keeps of itself: its record, key, presets,
// failures and what it learned of each architecture
func (k kept) Keeps(cfg *config.Config) []backup.Kept {
	out := []backup.Kept{
		{Path: "localmodels", Shared: true, Kind: backup.Never},
		{Path: "localmodels/models.json", Shared: true, Kind: backup.State, Title: "Local models chosen"},
	}
	dir := k.engine.ModelsDir()
	if rel, err := filepath.Rel(cfg.Dir(), dir); err == nil && fsx.Within(dir, cfg.Dir()) {
		return append(out, backup.Kept{Path: filepath.ToSlash(rel), Shared: true, Kind: backup.Never})
	}
	return append(out, backup.Kept{Path: dir, Kind: backup.Never})
}
