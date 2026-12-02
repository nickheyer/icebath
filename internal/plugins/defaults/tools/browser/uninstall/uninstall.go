package uninstall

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

func Register(registry *uninstall.Registry, b *tools.Browser) {
	registry.Register(left{browser: b})
}

// The launcher state of the shared browser profiles, which every icebath of the computer shares under the user's state folder: the Chromium
// of owners that are gone, every other icebath having ended by then, is stopped first, then the folder goes with the program
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	dir := tools.SharedState()
	if !fsx.Lexists(dir) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Launcher state of shared browser profiles", Where: dir, Part: uninstall.Program, Paths: []string{dir},
		Remove: func(context.Context) error {
			l.browser.Reap()
			return nil
		}}}
}
