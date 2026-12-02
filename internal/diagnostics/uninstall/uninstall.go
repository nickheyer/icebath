package uninstall

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/diagnostics"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	diagnostics *diagnostics.Diagnostics
}

func Register(host *uninstall.Uninstall, di *diagnostics.Diagnostics) {
	host.Register(left{diagnostics: di})
}

// What the diagnostics wrote outside the settings folder, which goes with the program: the folder of the memory dumps when Dump folder
// puts it elsewhere, and the CPU profile with the lock beside it
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if folder := l.diagnostics.Folder(); outside(cfg.Dir(), folder) && fsx.Lexists(folder) {
		out = append(out, uninstall.Leftover{Title: "Memory dumps", Where: fsx.Tilde(folder), Part: uninstall.Program, Paths: []string{folder}})
	}
	if path := strings.TrimSpace(cfg.GetString(diagnosticsconfig.CPUProfile)); path != "" {
		path = filepath.Clean(fsx.ExpandHome(path))
		var paths []string
		for _, each := range []string{path, path + ".lock"} {
			if outside(cfg.Dir(), each) && fsx.Lexists(each) {
				paths = append(paths, each)
			}
		}
		if len(paths) > 0 {
			out = append(out, uninstall.Leftover{Title: "CPU profile", Where: fsx.Tilde(path), Part: uninstall.Program, Paths: paths})
		}
	}
	return out
}

// Whether the path lies outside the settings folder, which goes on its own when the data of every profile goes
func outside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
