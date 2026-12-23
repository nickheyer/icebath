package uninstall

import (
	"context"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct {
	backup *backup.Backup
}

func Register(host *uninstall.Uninstall, bk *backup.Backup) {
	host.Register(left{backup: bk})
}

// Leftovers reports an external backup directory, and the archives clients uploaded for a restore, so users see them before
// confirming data removal.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, folder := range l.backup.Outside() {
		out = append(out, uninstall.Leftover{Title: "Backup folder", Where: folder, Part: uninstall.Data, Paths: []string{folder}})
	}
	if uploads := filepath.Join(cfg.Dir(), backup.UploadsFolder); fsx.IsDir(uploads) {
		out = append(out, uninstall.Leftover{Title: "Backup uploads folder", Where: uploads, Part: uninstall.Data, Paths: []string{uploads}})
	}
	return out
}
