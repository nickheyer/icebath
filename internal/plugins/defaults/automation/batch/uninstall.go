package batch

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns each profile's batch folder when its Folder setting puts it outside the profile folder and the settings folder. Each is
// removed with its profile's data.
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		folder := server.Folder(cfg.In(name))
		if !fsx.Exists(folder) || fsx.Inside(folder, cfg.ProfileDir(name)) || fsx.Inside(folder, cfg.Dir()) {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Batch folder", Where: folder, Part: uninstall.Data, Profile: name,
			Paths: []string{folder}})
	}
	return out
}
