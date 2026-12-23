package agent

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func registerUninstall(registry *uninstall.Registry) {
	registry.Register(left{})
}

// Leftovers returns the shared cache folder of attached images, removed during uninstallation and again on exit.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if dir := agentconfig.Attached(); fsx.Lexists(dir) {
		out = append(out, uninstall.Leftover{Title: "Attached image folder", Where: dir, Part: uninstall.Program, Paths: []string{dir},
			Again: true})
	}
	return out
}
