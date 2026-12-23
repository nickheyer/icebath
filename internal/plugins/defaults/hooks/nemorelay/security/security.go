package security

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct {
	runtimes *runtimes.Runtimes
}

// Register adds security checks verifying that NeMo Relay config files, Python runtime, and bridge script are user-owned.
func Register(registry *security.Registry, rt *runtimes.Runtimes) {
	registry.Register(checks{runtimes: rt})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "nemorelay.plugins", Title: "NeMo Relay plugin permissions", Run: c.plugins},
		{Name: "nemorelay.folder", Title: "NeMo Relay runtime permissions", Global: true, Run: c.folder},
	}
}

// plugins flags profile plugin config files or parent folders that other users can modify or replace.
func (c checks) plugins(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !runtimes.On(cfg) {
		return nil, nil
	}
	files := []string{runtimes.PluginsFile(cfg)}
	if h := c.runtimes.Of(cfg); h != nil {
		for _, path := range h.Standing().Plugins.Report.Paths {
			if !slices.Contains(files, path) {
				files = append(files, path)
			}
		}
	}
	var out []security.Finding
	for _, file := range files {
		if !fsx.IsFile(file) {
			if dir := filepath.Dir(file); fsx.IsDir(dir) {
				found, err := security.Swappable(dir, file+":", "the NeMo Relay plugins folder")
				if err != nil {
					return nil, err
				}
				out = append(out, found...)
			}
			continue
		}
		found, err := security.Swappable(file, file+":", "the NeMo Relay plugins file "+file+", which controls code that can read and modify "+
			"every prompt, reply, and tool call")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// folder flags the NeMo Relay Python interpreter or bridge script if modifiable by other users.
func (c checks) folder(_ context.Context, _ *config.Config) ([]security.Finding, error) {
	python, ok := c.runtimes.Python()
	if !ok {
		return nil, nil
	}
	out, err := security.Swappable(python, "python:", "the NeMo Relay Python interpreter")
	if err != nil {
		return nil, err
	}
	if script := bridge.Place(python); fsx.IsFile(script) {
		found, err := security.Swappable(script, "bridge:", "the NeMo Relay bridge script")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
