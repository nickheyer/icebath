package packages

import (
	"context"
	"path/filepath"
	"runtime"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Sentence telling a person where to install an extra, naming it as they know it
func (h *Packages) InstallHint(extra string) string {
	return "Install " + h.ExtraTitle(extra) + " in /programs."
}

// What a user calls an extra, its name for one no feature declares
func (h *Packages) ExtraTitle(name string) string {
	if e, ok := h.extra(name); ok {
		return e.Title
	}
	return name
}

// Interpreter of a Python set a feature of the profile runs its code in: the one installed, otherwise installed now when the profile lets
// features download what they need. The profile's use of it recorded, so it stays on this computer while the profile uses it. The refusal
// says where to install it
func (h *Packages) UseExtra(ctx context.Context, cfg *config.Config, name string) (string, error) {
	e, ok := h.extra(name)
	if !ok {
		return "", h.unknownExtra(name)
	}
	target := CurrentTarget()
	if reason := e.Unsupported[target]; reason != "" {
		return "", Failure(e.Title, "It can't be installed on this computer: "+reason, "none")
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
		return "", refuseLazy(ctx, e.Title, "its Python packages installed", true)
	}
	if err := agreeTo(ctx, e.Title, e.Name, e.Title+": its Python packages"); err != nil {
		return "", err
	}
	python, err := h.ProvisionExtra(ctx, cfg, e.Name, nil)
	if err != nil {
		return "", err
	}
	h.uses(cfg, e.Name)
	return python, nil
}

// Why an extra can't be installed on this machine, empty when it can. false for an extra no feature declares
func (h *Packages) ExtraUnsupported(name string) (string, bool) {
	e, ok := h.extra(name)
	if !ok {
		return "", false
	}
	return e.Unsupported[CurrentTarget()], true
}

// Folder of a Python package installed in a provisioned extra's environment, such as the one a native library ships in. false when the
// extra is not provisioned or holds no such package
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
