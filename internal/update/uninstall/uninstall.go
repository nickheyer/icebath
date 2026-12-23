package uninstall

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns update state directories and staged or backup binaries created outside the settings directory.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if shared := update.Shared(); fsx.Lexists(shared) {
		out = append(out, uninstall.Leftover{Title: "Update data folder", Where: shared, Part: uninstall.Program, Paths: []string{shared},
			Again: true})
	}
	program := install.Program()
	if program == "" {
		return out
	}
	paths := install.Aside(program)
	if staged := install.Staged(program); fsx.Lexists(staged) {
		paths = append(paths, staged)
	}
	// A copy is deleted first while the backups lock is held, so it never meets a starting icebath that looks at the same backup. A copy
	// that a running process still executes stays, and deleting Paths then leaves it for the cleanup after exit.
	for _, path := range paths {
		out = append(out, uninstall.Leftover{Title: "Update program copy", Where: path, Part: uninstall.Program, Paths: []string{path},
			Remove: func(context.Context) error {
				install.Discard(path)
				return nil
			}})
	}
	return out
}
