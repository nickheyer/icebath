package uninstall

import (
	"context"
	"errors"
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

// Leftovers returns the local model server, which runs apart from icebath and is stopped when the program is removed, and the local model
// files when the Models folder setting puts them outside the settings folder, which are removed with every profile's data.
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	if r, ok := l.engine.Running(); ok {
		out = append(out, uninstall.Leftover{Title: "Local model server", Where: fmt.Sprintf("127.0.0.1:%d", r.Port), Part: uninstall.Program,
			Runs: true, Remove: func(context.Context) error {
				l.engine.Stop(cfg)
				if _, ok := l.engine.Running(); ok {
					return errors.New("It was still running after it was asked to stop.")
				}
				return nil
			}})
	}
	dir := l.engine.ModelsDir()
	if !fsx.IsDir(dir) || fsx.Within(dir, cfg.Dir()) {
		return out
	}
	if paths := l.ours(dir); len(paths) > 0 {
		out = append(out, uninstall.Leftover{Title: "Local model files", Where: dir, Part: uninstall.Data, Paths: paths})
	}
	return out
}

// ours returns what icebath put in the models folder: the folder itself when it contains nothing else, otherwise the model files and the
// companion file folder. Anything else the user keeps there stays.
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
