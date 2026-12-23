package computeruse

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

type left struct {
	packages *packages.Packages
}

func registerUninstall(registry *uninstall.Registry, pk *packages.Packages) {
	registry.Register(left{packages: pk})
}

// Leftovers returns computer-use autostart entries (systemd units, XDG autostart files, and Windows logon tasks)
// to remove on uninstall.
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, start := range cua.Autostarts(l.packages.Fetched()) {
		title, where := "Computer use autostart entry", start.Path
		switch {
		case start.Path == "":
			title, where = "Computer use logon task", start.Name
		case start.Systemd:
			title = "Computer use service"
		}
		out = append(out, uninstall.Leftover{Title: title, Where: where, Part: uninstall.Program, Runs: start.Systemd, Remove: start.Remove})
	}
	return out
}
