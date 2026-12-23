package design

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns downloaded Impeccable engine binaries and their verification stamps for uninstallation.
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, program := range packs.Downloads(cfg) {
		paths := []string{program}
		if stamp := program + ".verified"; fsx.IsFile(stamp) {
			paths = append(paths, stamp)
		}
		out = append(out, uninstall.Leftover{Title: "Impeccable engine", Where: program, Part: uninstall.Program, Paths: paths})
	}
	return out
}
