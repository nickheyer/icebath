package security

import (
	"context"
	"path/filepath"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct {
	runtimes *runtimes.Runtimes
}

// Who may change what NeMo Relay runs: its plugins see every prompt, reply and tool call of the profile and can change them, so the files
// that say which plugins run, and the runtime and bridge that run them, must be the person's alone
func Register(registry *security.Registry, rt *runtimes.Runtimes) {
	registry.Register(checks{runtimes: rt})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "nemorelay.plugins", Title: "Who decides the NeMo Relay plugins", Run: c.plugins},
		{Name: "nemorelay.folder", Title: "Who may change the NeMo Relay runtime", Global: true, Run: c.folder},
	}
}

// The plugins files of a profile with Relay on that others may change, or put another in place of: its own file, and every file the runtime
// last read the plugins from, the system's among them. Whoever changes one decides code that sees and changes all the sessions do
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
				found, err := security.Swappable(dir, file+":", "the folder of the NeMo Relay plugins file")
				if err != nil {
					return nil, err
				}
				out = append(out, found...)
			}
			continue
		}
		found, err := security.Swappable(file, file+":", "the NeMo Relay plugins file "+file+", which decides code that sees and changes "+
			"every prompt, reply and tool call")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

// The runtime others may change: the interpreter of its environment and the bridge icebath writes into it, each run as the person with
// every prompt, reply and tool call of the profiles with Relay on
func (c checks) folder(_ context.Context, _ *config.Config) ([]security.Finding, error) {
	python, ok := c.runtimes.Python()
	if !ok {
		return nil, nil
	}
	out, err := security.Swappable(python, "python:", "the interpreter of the NeMo Relay runtime")
	if err != nil {
		return nil, err
	}
	if script := bridge.Place(python); fsx.IsFile(script) {
		found, err := security.Swappable(script, "bridge:", "the bridge of the NeMo Relay runtime")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
