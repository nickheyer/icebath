package browser

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct {
	browser *tools.Browser
}

func registerUninstall(registry *uninstall.Registry, b *tools.Browser) {
	registry.Register(left{browser: b})
}

// Leftovers returns the shared browser state directory and stops orphaned Chromium processes before removing it.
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
