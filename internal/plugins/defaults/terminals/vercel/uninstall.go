package vercel

import (
	"context"
	"maps"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	vercelterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/vercel/terminal"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns remote Vercel sandbox snapshots for each profile so they can be deleted with profile data.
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
			out = append(out, uninstall.Leftover{Title: "Vercel sandbox snapshot", Where: id, Part: uninstall.Data, Profile: name,
				Remove: func(ctx context.Context) error { return vercelterminal.DeleteSnapshot(ctx, of, id) }})
		}
	}
	return out
}
