package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/internal/update"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns what this install's updates created outside the settings folder: the update data folder its processes share, with
// the lock, the last version check and the swap journal, and each program copy an update moved aside or staged beside the program. Every
// running process in the install can write the update data folder again, so it is removed once more after icebath closes.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if shared := update.Shared(); fsx.Lexists(shared) {
		out = append(out, uninstall.Leftover{Title: "Update data folder", Where: shared, Part: uninstall.Program, Paths: []string{shared},
			Again: true})
	}
	program := install.Current().Program
	if program == "" {
		return out
	}
	paths := install.Aside(program)
	if staged := install.Staged(program); fsx.Lexists(staged) {
		paths = append(paths, staged)
	}
	for _, path := range paths {
		out = append(out, uninstall.Leftover{Title: "Update program copy", Where: path, Part: uninstall.Program, Paths: []string{path}})
	}
	return out
}
