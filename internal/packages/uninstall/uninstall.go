package uninstall

import (
	"context"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	packages *packages.Packages
}

func Register(host *uninstall.Uninstall, pk *packages.Packages) {
	host.Register(left{packages: pk})
}

// Leftovers returns what the package manager fetched and built for icebath, such as Chromium, Node and the Python environments, which is
// removed with the program. An icebath installed again fetches what it needs again, and the pins and choices stay in the settings. The
// command links it created on PATH are removed first, one item for each link folder, and only links it created are removed.
func (l left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	var folders []string
	for _, link := range l.packages.Links() {
		if fsx.Lexists(link.Path()) && !slices.Contains(folders, link.Folder) {
			folders = append(folders, link.Folder)
		}
	}
	for _, folder := range folders {
		out = append(out, uninstall.Leftover{Title: "Package command links", Where: folder, Part: uninstall.Program, Remove: l.packages.Unlink})
	}
	for _, dir := range l.packages.Fetched() {
		if fsx.Lexists(dir) {
			out = append(out, uninstall.Leftover{Title: "Package manager folder", Where: dir, Part: uninstall.Program, Paths: []string{dir}})
		}
	}
	return out
}
