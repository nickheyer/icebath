package browser

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	browser *tools.Browser
}

func registerUninstall(registry *uninstall.Registry, b *tools.Browser) {
	registry.Register(left{browser: b})
}

// Leftovers returns the shared browser profiles, with the launcher state every icebath on the computer keeps in the user's state folder.
// Their Chromium processes with exited owners are stopped with the other running items, after every other icebath has exited, and the
// folder is removed with the program.
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := tools.SharedState()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Shared browser profiles", Where: dir, Part: uninstall.Program, Runs: true, Paths: []string{dir},
		Remove: func(context.Context) error {
			l.browser.Reap()
			return nil
		}}}
}
