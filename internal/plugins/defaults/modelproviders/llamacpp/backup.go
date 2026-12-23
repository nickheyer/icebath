package llamacpp

import (
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type kept struct {
	engine *engine.Engine
}

func registerBackup(registry *backup.Registry, e *engine.Engine) {
	registry.Register(kept{engine: e})
}

// Keeps backs up the downloaded model manifest (localmodels/models.json) while excluding large model weights and machine-local server state.
func (k kept) Keeps(cfg *config.Config) []backup.Kept {
	out := []backup.Kept{
		{Path: "localmodels", Shared: true, Kind: backup.Never},
		{Path: "localmodels/models.json", Shared: true, Kind: backup.State, Title: "Downloaded local models"},
	}
	dir := k.engine.ModelsDir()
	if rel, err := filepath.Rel(cfg.Dir(), dir); err == nil && fsx.Within(dir, cfg.Dir()) {
		return append(out, backup.Kept{Path: filepath.ToSlash(rel), Shared: true, Kind: backup.Never})
	}
	return append(out, backup.Kept{Path: dir, Kind: backup.Never})
}
