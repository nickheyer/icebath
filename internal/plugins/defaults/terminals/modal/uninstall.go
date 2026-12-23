package modal

import (
	"context"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modalterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/modal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns persisted Modal sandbox snapshots for each profile so uninstall can delete them.
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		of := cfg.In(name)
		kept := modalterminal.Snapshots(of)
		for _, task := range slices.Sorted(maps.Keys(kept)) {
			id := kept[task]
			out = append(out, uninstall.Leftover{Title: "Modal sandbox snapshot", Where: id, Part: uninstall.Data, Profile: name,
				Remove: func(ctx context.Context) error { return modalterminal.DeleteSnapshot(ctx, of, id) }})
		}
	}
	return out
}
