package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Folders of batches a profile keeps outside its own folder and outside the settings folder, as its Folder setting names one, which go
// with the data of that profile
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
		out = append(out, uninstall.Leftover{Title: "Batches of " + name, Where: folder, Part: uninstall.Data, Profile: name,
			Paths: []string{folder}})
	}
	return out
}
