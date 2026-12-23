package uninstall

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct {
	diagnostics *diagnostics.Diagnostics
}

func Register(host *uninstall.Uninstall, di *diagnostics.Diagnostics) {
	host.Register(left{diagnostics: di})
}

// Leftovers returns the memory dump folder when it lies outside the settings folder. CPU profiles always live in the logs folder inside
// the settings folder, so they leave nothing behind.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if folder := l.diagnostics.Folder(); outside(cfg.Dir(), folder) && fsx.Lexists(folder) {
		out = append(out, uninstall.Leftover{Title: "Memory dump folder", Where: folder, Part: uninstall.Program, Paths: []string{folder}})
	}
	return out
}

// outside reports whether path lies outside dir.
func outside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
