package uninstall

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the files the agent desktops keep outside the profile folders, which are removed with the program, and the system
// packages the agent desktop install added, which stay. The desktops themselves stop with each profile's activity.
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	for _, path := range botdesktop.Shared() {
		if fsx.Lexists(path) {
			out = append(out, uninstall.Leftover{Title: "Agent desktop lock file", Where: path, Part: uninstall.Program, Paths: []string{path}})
		}
	}
	if _, packages, ok := botdesktop.InstalledPackages(cfg); ok {
		out = append(out, uninstall.Leftover{Title: "Agent desktop packages", Where: strings.Join(packages, ", "), Part: uninstall.Program,
			Kept: "Other programs may need these system packages."})
	}
	return out
}
