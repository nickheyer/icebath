package uninstall

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	engine *engine.Engine
}

func Register(registry *uninstall.Registry, e *engine.Engine) {
	registry.Register(left{engine: e})
}

// The local model server, which runs apart from icebath and goes when the program goes, and the models folder where Models folder puts it
// outside the icebath folder, which goes with the data of every profile
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if r, ok := l.engine.Running(); ok {
		out = append(out, uninstall.Leftover{Title: "Local model server", Where: fmt.Sprintf("process %d on port %d", r.PID, r.Port),
			Part: uninstall.Program, Runs: true, Remove: func(context.Context) error {
				l.engine.Stop(cfg)
				return nil
			}})
	}
	dir := l.engine.ModelsDir()
	if !fsx.IsDir(dir) || fsx.Within(dir, cfg.Dir()) {
		return out
	}
	return append(out, uninstall.Leftover{Title: "Local models folder", Where: dir, Part: uninstall.Data, Paths: l.ours(dir)})
}

// What of the models folder icebath put there: the folder itself where it holds nothing else, otherwise the files of the models and the
// folder of their companions, what a user keeps beside them left as it is
func (l left) ours(dir string) []string {
	ours := map[string]bool{l.engine.AssetsDir(): true}
	for _, m := range l.engine.Models() {
		for _, part := range append(slices.Clone(m.Parts), m.Projector) {
			if part != "" && fsx.Lexists(part) {
				ours[filepath.Clean(part)] = true
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	whole := true
	for _, entry := range entries {
		if !ours[filepath.Join(dir, entry.Name())] {
			whole = false
		}
	}
	if whole {
		return []string{dir}
	}
	var paths []string
	for _, entry := range entries {
		if path := filepath.Join(dir, entry.Name()); ours[path] {
			paths = append(paths, path)
		}
	}
	return paths
}
