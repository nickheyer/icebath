package packages

import (
	"context"
	"path/filepath"
	"runtime"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// InstallHint returns a user-facing instruction for installing extra with /programs install.
func (h *Packages) InstallHint(extra string) string {
	name := extra
	if e, ok := h.extra(extra); ok {
		name = e.Name
	}
	return "Install " + h.ExtraTitle(extra) + " with /programs install " + name + "."
}

// ExtraTitle returns the display title for extra name, or name if unknown.
func (h *Packages) ExtraTitle(name string) string {
	if e, ok := h.extra(name); ok {
		return e.Title
	}
	return name
}

// UseExtra returns the interpreter path for Python extra name, provisioning it on demand if allowed, and records profile usage.
func (h *Packages) UseExtra(ctx context.Context, cfg *config.Config, name string) (string, error) {
	e, ok := h.extra(name)
	if !ok {
		return "", h.unknownExtra(name)
	}
	target := CurrentTarget()
	if reason := e.Unsupported[target]; reason != "" {
		return "", Failure(e.Title, "Unsupported on this system: "+reason, "none")
	}
	standing, err := h.extraStanding(e, target)
	if err != nil {
		return "", err
	}
	if python, found := h.ExtraPython(e.Name); found && (standing == Current || standing == Outdated) {
		h.uses(cfg, e.Name)
		return python, nil
	}
	if !h.LazyAllowed(cfg) {
		return "", refuseLazy(ctx, e.Title, "its Python packages", true)
	}
	if err := agreeTo(ctx, e.Title, e.Name, e.Title+": Python packages"); err != nil {
		return "", err
	}
	python, err := h.ProvisionExtra(ctx, cfg, e.Name, nil)
	if err != nil {
		return "", err
	}
	h.uses(cfg, e.Name)
	return python, nil
}

// ExtraUnsupported returns the incompatibility reason for extra name on the current target, or false if unknown.
func (h *Packages) ExtraUnsupported(name string) (string, bool) {
	e, ok := h.extra(name)
	if !ok {
		return "", false
	}
	return e.Unsupported[CurrentTarget()], true
}

// ExtraModule returns the site-packages directory for module inside a provisioned extra, or false if missing.
func (h *Packages) ExtraModule(extra, module string) (string, bool) {
	python, ok := h.ExtraPython(extra)
	if !ok {
		return "", false
	}
	venv := filepath.Dir(filepath.Dir(python))
	sites := []string{filepath.Join(venv, "Lib", "site-packages")}
	if runtime.GOOS != "windows" {
		sites, _ = filepath.Glob(filepath.Join(venv, "lib", "python*", "site-packages"))
	}
	for _, site := range sites {
		dir := filepath.Join(site, module)
		if fsx.IsFile(filepath.Join(dir, "__init__.py")) {
			return dir, true
		}
	}
	return "", false
}
