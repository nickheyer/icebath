package packages

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Maximum cached Python interpreter probe results.
const probesKept = 32

// probes caches Python 3.8+ compatibility probe results.
type probes struct {
	mu    sync.Mutex
	order []string
	known map[string]bool
}

// PythonNames returns candidate Python executable filenames searched on PATH.
func PythonNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"python.exe", "python3.exe"}
	}
	return []string{"python3", "python"}
}

// Usable reports whether python is Python 3.8 or newer, caching successful probe results.
func (h *Packages) Usable(python string, env map[string]string) bool {
	p := &h.probes
	p.mu.Lock()
	known, ok := p.known[python]
	p.mu.Unlock()
	if ok {
		return known
	}
	probe, err := run(context.Background(), command{argv: []string{python, "-c", "import sys; sys.exit(0 if sys.version_info >= (3, 8) else 1)"}, env: env,
		timeout: 5 * time.Second})
	if err != nil {
		return false
	}
	usable := probe.code == 0
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.known == nil {
		p.known = map[string]bool{}
	}
	if _, seen := p.known[python]; !seen {
		if len(p.order) >= probesKept {
			delete(p.known, p.order[0])
			p.order = p.order[1:]
		}
		p.order = append(p.order, python)
	}
	p.known[python] = usable
	return usable
}

// OnPath returns the first usable Python 3.8+ executable found in path.
func (h *Packages) OnPath(path string, env map[string]string) string {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		for _, name := range PythonNames() {
			if candidate := filepath.Join(dir, name); fsx.Executable(candidate) && h.Usable(candidate, env) {
				return candidate
			}
		}
	}
	return ""
}

// Python locates a usable Python 3.8+ interpreter on PATH or installs managed Python when needed.
func (h *Packages) Python(ctx context.Context, cfg *config.Config, env map[string]string, needs string) (string, error) {
	if found := h.OnPath(env[pathKey(env)], env); found != "" {
		return found, nil
	}
	if _, err := h.Ensure(ctx, cfg, Python, Ensuring{Base: env}); err != nil {
		return "", fmt.Errorf("%s, but no Python 3.8+ interpreter was found on PATH and installing managed Python failed: %w", needs, err)
	}
	installed, err := h.Installed(Python, false)
	if err != nil || installed == nil || installed.Binary == "" {
		return "", errors.New(needs + ", but no Python 3.8+ interpreter was found on PATH")
	}
	return installed.Binary, nil
}
