package batch

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns custom batch directories located outside the profile and config directories so they are removed with profile data.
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
