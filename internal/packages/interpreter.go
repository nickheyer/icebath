package packages

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Most interpreters a probe verdict is remembered for, the oldest forgotten first
const probesKept = 32

// Interpreters found usable or not
type probes struct {
	mu    sync.Mutex
	order []string
	known map[string]bool
}

// Names the interpreter goes by on PATH, in the order they are looked for
func PythonNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"python.exe", "python3.exe"}
	}
	return []string{"python3", "python"}
}

// Whether the interpreter is Python 3.8 or newer, probed in the environment it runs in, the variables of this machine alone when nil, and a
// probe that could not run remembered as neither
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

// First Python 3.8 or newer on the search path, probed with the environment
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

// Python 3.8 or newer that runs what the caller needs, such as "browser_exec runs Python code": the first on the environment's PATH,
// otherwise icebath's own, installed when missing and the profile allows it
func (h *Packages) Python(ctx context.Context, cfg *config.Config, env map[string]string, needs string) (string, error) {
	if found := h.OnPath(env[pathKey(env)], env); found != "" {
		return found, nil
	}
	if _, err := h.Ensure(ctx, cfg, Python, Ensuring{Base: env}); err != nil {
		return "", fmt.Errorf("%s and did not find a Python 3.8 or newer interpreter on PATH, and installing icebath's own failed: %w", needs, err)
	}
	installed, err := h.Installed(Python, false)
	if err != nil || installed == nil || installed.Binary == "" {
		return "", errors.New(needs + " and did not find a Python 3.8 or newer interpreter on PATH")
	}
	return installed.Binary, nil
}
