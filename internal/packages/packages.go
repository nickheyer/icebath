// Package packages manages shared pinned tools, runtimes, and isolated Python environments across icebath profiles.
package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/config"
	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Core package names managed by icebath.
const (
	Python = "python"
	UV     = "uv"
	Node   = "node"
	NPM    = "npm"
	Git    = "git"
	GH     = "gh"
	PNPM   = "pnpm"
	Just   = "just"
)

// RuntimeDirEnv overrides the default tool store directory.
const RuntimeDirEnv = "ICEBATH_RUNTIME_DIR"

// Registrant provides tool packages and Python dependency sets for a feature.
type Registrant interface {
	Packages() []Package
	Extras() []Extra
}

// Settle runs post-install setup for a newly installed package.
type Settle func(ctx context.Context, cfg *config.Config, binary string, r Reporter) error

// Settles maps package names to post-install Settle callbacks.
type Settles map[string]Settle

func (Settles) Packages() []Package { return nil }

func (Settles) Extras() []Extra { return nil }

// Declared is a static Registrant holding fixed tool and extra definitions.
type Declared struct {
	Tools []Package
	Sets  []Extra
}

func (d Declared) Packages() []Package { return d.Tools }

func (d Declared) Extras() []Extra { return d.Sets }

// Registry holds the features that declare programs and Python sets.
type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Packages
}

// Register appends registrant.
func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Packages collects the programs every registrant declares.
func (r *Registry) Packages() []Package {
	var packages []Package
	for _, registrant := range r.registrants {
		packages = append(packages, registrant.Packages()...)
	}
	return packages
}

// Extras collects the Python sets every registrant declares.
func (r *Registry) Extras() []Extra {
	var extras []Extra
	for _, registrant := range r.registrants {
		extras = append(extras, registrant.Extras()...)
	}
	return extras
}

// settles collects Settle hooks across registries, panicking on duplicate package entries.
func (r *Registry) settles(into Settles) {
	for _, registrant := range r.registrants {
		switch got := registrant.(type) {
		case Settles:
			for name, settle := range got {
				if _, taken := into[name]; taken {
					panic("packages: duplicate settle hook for " + name)
				}
				into[name] = settle
			}
		case *Registry:
			got.settles(into)
		}
	}
}

// Host returns the parent Packages instance for this registry.
func (r *Registry) Host() *Packages {
	return r.host
}

// Packages coordinates the shared tool store, Python environments, and program link state.
type Packages struct {
	Registry
	config *config.Config

	mu sync.Mutex
	// Lazily populated declaration index and settle hooks.
	byName  map[string]*Package
	extras  map[string]*Extra
	settled Settles
	// Guards the single per-process libatomic installation attempt.
	trying    sync.Mutex
	libatomic *attempt
	// Cached Python 3.8+ probe verdicts.
	probes probes
	// Tracks profile usage records already persisted in this process.
	remembered sync.Map
	// Cached expected pin inputs per extra.
	wanting sync.Mutex
	wanted  map[string]wanted
	// Short-lived cache for non-installing Program lookups.
	looking sync.Mutex
	lookups map[programKey]*programLookup
	// Optional hook building child process environments per profile.
	spawning atomic.Pointer[func(cfg *config.Config, extra map[string]string) map[string]string]
	// Optional hook invoking sudo with interactive password prompting (defaults to sudo -n).
	sudoing atomic.Pointer[func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)]
	// Latest link upkeep errors.
	linked linking
	// Touches this installation's record in the store once per process, so its pins stay claimed while it runs.
	claimed sync.Once
	// Functions ListenExtras tells the name of an extra whose Python environment was installed, updated or removed, under their own lock
	hearing  sync.Mutex
	hearers  map[int]func(name string)
	listened int
}

// New returns the programs of the profiles cfg serves, with the shared runtimes icebath itself declares (runtimes).
func New(cfg *config.Config) *Packages {
	h := &Packages{config: cfg}
	h.Registry.host = h
	packagesconfig.Register(cfg)
	h.Register(runtimes())
	return h
}

// Spawning sets the callback used to construct child environments matching the active profile.
func (h *Packages) Spawning(env func(cfg *config.Config, extra map[string]string) map[string]string) {
	h.spawning.Store(&env)
}

// Sudoing sets the callback used to invoke sudo with interactive password prompting.
func (h *Packages) Sudoing(sudo func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)) {
	h.sudoing.Store(&sudo)
}

// sudo prepares an elevated command and optional stdin for the profile in cfg, using the Sudoing hook or sudo -n. The hook reads that
// profile's sudo password setting and asks that profile's windows for a password.
func (h *Packages) sudo(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error) {
	if sudo := h.sudoing.Load(); sudo != nil && *sudo != nil {
		return (*sudo)(ctx, cfg, argv)
	}
	return append([]string{"sudo", "-n"}, argv[1:]...), "", nil
}

// spawned builds a child process environment for cfg using Spawning or the machine environment.
func (h *Packages) spawned(cfg *config.Config) map[string]string {
	if env := h.spawning.Load(); env != nil && *env != nil {
		return (*env)(cfg, nil)
	}
	return proc.Machine()
}

// Register adds a registrant and binds nested registries to this host.
func (h *Packages) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// index builds and validates the package, extra, and settle maps once.
func (h *Packages) index() (map[string]*Package, map[string]*Extra) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byName != nil {
		return h.byName, h.extras
	}
	byName, extras := map[string]*Package{}, map[string]*Extra{}
	for _, p := range h.Registry.Packages() {
		if p.Name == "" {
			panic("packages: package has empty name")
		}
		if _, taken := byName[p.Name]; taken {
			panic("packages: duplicate package " + p.Name)
		}
		if !p.Internal && (p.About == "" || p.Feature == "") {
			panic("packages: package " + p.Name + " is missing About or Feature")
		}
		byName[p.Name] = &p
	}
	for _, e := range h.Registry.Extras() {
		e.Name = extraKey(e.Name)
		if _, taken := extras[e.Name]; taken {
			panic("packages: duplicate extra " + e.Name)
		}
		if e.Title == "" || e.About == "" || e.Feature == "" {
			panic("packages: extra " + e.Name + " is missing Title, About, or Feature")
		}
		extras[e.Name] = &e
	}
	settled := Settles{}
	h.Registry.settles(settled)
	for name := range settled {
		if _, declared := byName[name]; !declared {
			panic("packages: settle hook registered for unknown package " + name)
		}
	}
	h.byName, h.extras, h.settled = byName, extras, settled
	return byName, extras
}

// settleOf returns the Settle hook for name, or nil if none is registered.
func (h *Packages) settleOf(name string) Settle {
	h.index()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.settled[name]
}

// Package returns the registered Package definition for name.
func (h *Packages) Package(name string) (*Package, error) {
	byName, _ := h.index()
	if p, ok := byName[name]; ok {
		return p, nil
	}
	return nil, &UnknownError{Name: name}
}

// Names returns sorted names of all registered packages.
func (h *Packages) Names() []string {
	byName, _ := h.index()
	return slices.Sorted(func(yield func(string) bool) {
		for name := range byName {
			if !yield(name) {
				return
			}
		}
	})
}

// UnknownError reports a lookup for an unregistered package name.
type UnknownError struct{ Name string }

func (e *UnknownError) Error() string {
	return "Unknown program " + e.Name + ". /programs lists the programs."
}

// walk returns packages for names in topological dependency order, rejecting dependency cycles.
func (h *Packages) walk(names []string, target string) ([]*Package, error) {
	seen := map[string]bool{}
	var order []*Package
	var visit func(name string, chain []string) error
	visit = func(name string, chain []string) error {
		if slices.Contains(chain, name) {
			return fmt.Errorf("dependency cycle detected: %s", strings.Join(append(slices.Clone(chain), name), " → "))
		}
		if seen[name] {
			return nil
		}
		p, err := h.Package(name)
		if err != nil {
			return err
		}
		next := append(slices.Clone(chain), name)
		for _, dep := range p.depsOn(target) {
			if err := visit(dep, next); err != nil {
				return err
			}
		}
		if !seen[name] {
			seen[name] = true
			order = append(order, p)
		}
		return nil
	}
	for _, name := range names {
		if err := visit(name, nil); err != nil {
			return nil, err
		}
	}
	return order, nil
}

// dir returns the root icebath state directory.
func (h *Packages) dir() string {
	return h.config.Dir()
}

// storeRoot returns the package store directory (ICEBATH_RUNTIME_DIR or <dir>/tools).
func (h *Packages) storeRoot() string {
	if override := os.Getenv(RuntimeDirEnv); override != "" {
		if abs, err := filepath.Abs(override); err == nil {
			return abs
		}
		return override
	}
	return filepath.Join(h.dir(), "tools")
}

// partials returns the directory for resumable partial downloads.
func (h *Packages) partials() string {
	return filepath.Join(h.dir(), "cache", "partials")
}

// uvCache returns the shared uv cache directory.
func (h *Packages) uvCache() string {
	return filepath.Join(h.dir(), "cache", "uv")
}

// buildToolsRoot returns the directory holding native build tools (vcpkg, OpenSSL), downloaded installers, and the native build log.
func (h *Packages) buildToolsRoot() string {
	return filepath.Join(h.dir(), "build-tools")
}

// Fetched returns cache and store directories that can be safely cleared and re-fetched.
func (h *Packages) Fetched() []string {
	return []string{h.storeRoot(), h.partials(), h.uvCache(), h.termuxCache(), h.extrasRoot(), h.buildToolsRoot()}
}

// stateDir returns the shared packages state directory across all profiles.
func (h *Packages) stateDir() string {
	return filepath.Join(h.dir(), "packages")
}
