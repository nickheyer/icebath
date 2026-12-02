package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
)

type left struct {
	packages *packages.Packages
}

func Register(registry *uninstall.Registry, pk *packages.Packages) {
	registry.Register(left{packages: pk})
}

// The ways the computer use driver icebath's package manager installed starts on its own: systemd user units, XDG autostart entries and
// the Windows logon task, which would start a program that is gone once the program goes
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, start := range cua.Autostarts(l.packages.Fetched()) {
		where := start.Name
		if start.Path != "" {
			where = start.Path
		}
		out = append(out, uninstall.Leftover{Title: "Computer use driver started on its own, by a " + start.Kind, Where: where,
			Part: uninstall.Program, Runs: start.Systemd, Remove: start.Remove})
	}
	return out
}
