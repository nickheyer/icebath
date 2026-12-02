package uninstall

import (
	"context"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(registry *uninstall.Registry) {
	registry.Register(left{})
}

// The engines of Impeccable icebath downloaded outside its folder, where Impeccable's launchers keep them, each with the stamp that says it
// was checked: they go with the program
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, program := range packs.Downloads(cfg) {
		paths := []string{program}
		if stamp := program + ".verified"; fsx.IsFile(stamp) {
			paths = append(paths, stamp)
		}
		out = append(out, uninstall.Leftover{Title: "Engine of Impeccable icebath downloaded", Where: filepath.Dir(program),
			Part: uninstall.Program, Paths: paths})
	}
	return out
}
