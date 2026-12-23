package uninstall

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct {
	packages *packages.Packages
}

// Register adds the programs and their store to what an uninstall removes.
func Register(host *uninstall.Uninstall, pk *packages.Packages) {
	host.Register(left{packages: pk})
}

// Leftovers returns downloaded programs, Python environments, and PATH symlinks removed during uninstallation.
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
