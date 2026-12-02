package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	backup *backup.Backup
}

func Register(host *uninstall.Uninstall, bk *backup.Backup) {
	host.Register(left{backup: bk})
}

// The folder of archives when the settings put it outside the settings folder, which goes only with the data of every profile, listed so
// the person sees their backups go before they confirm
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, folder := range l.backup.Outside() {
		out = append(out, uninstall.Leftover{Title: "Backups", Where: fsx.Tilde(folder), Part: uninstall.Data, Paths: []string{folder}})
	}
	return out
}
