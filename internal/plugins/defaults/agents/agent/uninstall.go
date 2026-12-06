package agent

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns the attached image folder in the cache that all this user's icebath processes share, with images that are not the
// user's own files, clipboard images and rendered PDF pages. It also returns the pasted image folder in the temporary folder, which a
// composer without its own folder uses. Both are removed with the program, and once more after icebath closes, because an open window can
// paste into them again.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if dir := agentconfig.Attached(); fsx.Lexists(dir) {
		out = append(out, uninstall.Leftover{Title: "Attached image folder", Where: dir, Part: uninstall.Program, Paths: []string{dir},
			Again: true})
	}
	if dir := cards.PastedFallback(); fsx.Lexists(dir) {
		out = append(out, uninstall.Leftover{Title: "Pasted image folder", Where: dir, Part: uninstall.Program, Paths: []string{dir},
			Again: true})
	}
	return out
}
