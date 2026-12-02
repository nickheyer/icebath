package uninstall

import (
	"context"
	"path/filepath"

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

// What updates of this install left outside the settings folder: the folder its processes share for its updates, with the lock, the last
// look for a newer version and the journal of a swap, and the programs an update moved aside or staged beside the program
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if shared := update.Shared(); fsx.Lexists(shared) {
		out = append(out, uninstall.Leftover{Title: "What updates of this icebath share", Where: shared, Part: uninstall.Program,
			Paths: []string{shared}})
	}
	program := install.Current().Program
	if program == "" {
		return out
	}
	paths := install.Aside(program)
	if staged := install.Staged(program); fsx.Lexists(staged) {
		paths = append(paths, staged)
	}
	if len(paths) > 0 {
		out = append(out, uninstall.Leftover{Title: "Programs an update left beside icebath", Where: filepath.Dir(program),
			Part: uninstall.Program, Paths: paths})
	}
	return out
}
