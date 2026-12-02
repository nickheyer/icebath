package uninstall

import (
	"context"
	"maps"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	vercelterminal "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/vercel/terminal"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// The snapshots of the sandboxes of each profile kept on Vercel, which outlive the profile's folder: each goes with the data of its profile
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		of := cfg.In(name)
		kept := vercelterminal.Snapshots(of)
		for _, task := range slices.Sorted(maps.Keys(kept)) {
			id := kept[task]
			out = append(out, uninstall.Leftover{Title: "Vercel snapshot of a sandbox", Where: task + ", " + id, Part: uninstall.Data,
				Profile: name, Remove: func(ctx context.Context) error { return vercelterminal.DeleteSnapshot(ctx, of, id) }})
		}
	}
	return out
}
