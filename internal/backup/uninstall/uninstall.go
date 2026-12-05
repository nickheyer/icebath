package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct {
	backup *backup.Backup
}

func Register(host *uninstall.Uninstall, bk *backup.Backup) {
	host.Register(left{backup: bk})
}

// Leftovers returns the backup folder when the settings put it outside the settings folder. It is removed only with every profile's
// data, and listed so the user sees their backups in the plan before they confirm.
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, folder := range l.backup.Outside() {
		out = append(out, uninstall.Leftover{Title: "Backup folder", Where: folder, Part: uninstall.Data, Paths: []string{folder}})
	}
	return out
}
