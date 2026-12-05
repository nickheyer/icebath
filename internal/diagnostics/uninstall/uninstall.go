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

// Leftovers returns what the diagnostics wrote outside the settings folder, which is removed with the program: the memory dump folder when
// the Dump folder setting puts it elsewhere, and the CPU profile with its lock file.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if folder := l.diagnostics.Folder(); outside(cfg.Dir(), folder) && fsx.Lexists(folder) {
		out = append(out, uninstall.Leftover{Title: "Memory dump folder", Where: folder, Part: uninstall.Program, Paths: []string{folder}})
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
			out = append(out, uninstall.Leftover{Title: "CPU profile", Where: path, Part: uninstall.Program, Paths: paths})
		}
	}
	return out
}

// outside reports whether the path lies outside the settings folder, which is removed as a whole with every profile's data.
func outside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
