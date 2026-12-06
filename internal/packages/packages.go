// Packages icebath downloads and keeps on this machine for its features, every profile of the machine sharing them: pinned tools and runtimes
// in a hash checked store, and the Python environments features run their code in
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

	"github.com/nickheyer/icebath/v2/internal/config"
	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Packages the host itself runs on, declared by it
const (
	Python = "python"
	UV     = "uv"
	Node   = "node"
	NPM    = "npm"
	Git    = "git"
	GH     = "gh"
)

// Environment variable pointing a process at another tool store, such as the one an image ships
const RuntimeDirEnv = "ICEBATH_RUNTIME_DIR"

// What a feature needs on this machine: the tools it runs and the Python dependency sets it installs on request
type Registrant interface {
	Packages() []Package
	Extras() []Extra
}

// Readies an installed package for this machine once a user installed it, such as registering it with the system, telling the user what
// it does. A failure says what is left to do
type Settle func(ctx context.Context, cfg *config.Config, binary string, r Reporter) error

// What readies some packages once a user installed them, by package, which the feature that runs them registers
type Settles map[string]Settle

func (Settles) Packages() []Package { return nil }

func (Settles) Extras() []Extra { return nil }

// Declarations fixed once they are registered
type Declared struct {
	Tools []Package
	Sets  []Extra
}

func (d Declared) Packages() []Package { return d.Tools }

func (d Declared) Extras() []Extra { return d.Sets }

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Packages
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Packages() []Package {
	var packages []Package
	for _, registrant := range r.registrants {
		packages = append(packages, registrant.Packages()...)
	}
	return packages
}

func (r *Registry) Extras() []Extra {
	var extras []Extra
	for _, registrant := range r.registrants {
		extras = append(extras, registrant.Extras()...)
	}
	return extras
}

// What readies each package once it installs, those of nested registries too. A package readied twice is a mistake of the code
func (r *Registry) settles(into Settles) {
	for _, registrant := range r.registrants {
		switch got := registrant.(type) {
		case Settles:
			for name, settle := range got {
				if _, taken := into[name]; taken {
					panic("packages: package " + name + " is readied twice")
				}
				into[name] = settle
			}
		case *Registry:
			got.settles(into)
		}
	}
}

// Host the registry is nested in, through which features install, find and run their packages
func (r *Registry) Host() *Packages {
	return r.host
}

// The store of pinned tools and the Python environments of this machine
type Packages struct {
	Registry
	config *config.Config

	mu sync.Mutex
	// Declarations by name and what readies them, built on first use once every plugin registered
	byName  map[string]*Package
	extras  map[string]*Extra
	settled Settles
	// Answer of the one libatomic install this process tries, under a lock of its own, as the install may wait minutes on the package
	// manager and on a person giving the sudo password
	trying    sync.Mutex
	libatomic *attempt
	// Interpreters probed for being Python 3.8 or newer
	probes probes
	// Uses of programs and Python sets this process recorded for a profile, so each is written once
	remembered sync.Map
	// What the environment of each extra must record of its pins to stand current, by extra, as last worked out
	wanting sync.Mutex
	wanted  map[string]wanted
	// Answers of Program that install nothing, kept a short while
	looking sync.Mutex
	lookups map[programKey]*programLookup
	// Environment of a program run for a profile, nil until Spawning names it
	spawning atomic.Pointer[func(cfg *config.Config, extra map[string]string) map[string]string]
	// sudoing runs a program with sudo in the way available here, asking for the sudo password at the windows where sudo needs a password.
	// It is nil until Sudoing sets it, and until then sudo runs with -n and never asks for a password.
	sudoing atomic.Pointer[func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)]
	// What the last look at the links of the commands found wrong
	linked linking
}

func New(cfg *config.Config) *Packages {
	h := &Packages{config: cfg}
	h.Registry.host = h
	packagesconfig.Register(cfg)
	h.Register(runtimes())
	return h
}

// Spawning sets how the package manager builds the environment for a program it runs for a profile, such as uv installing the profile's
// Python packages or npm updating its features' Node packages. The environment matches the terminal's command environment: the profile's
// own variables, without the credentials that are hidden from every command.
func (h *Packages) Spawning(env func(cfg *config.Config, extra map[string]string) map[string]string) {
	h.spawning.Store(&env)
}

// Names what runs a program with sudo as it can run here, such as the install of a library Node needs from the distribution, asking the
// sudo password of whoever sits at a window where sudo needs one
func (h *Packages) Sudoing(sudo func(ctx context.Context, cfg *config.Config, argv []string) ([]string, string, error)) {
	h.sudoing.Store(&sudo)
}

// A program run with sudo as it can run here, and what goes on its stdin, by what Sudoing named. Through sudo -n before it named one
func (h *Packages) sudo(ctx context.Context, argv []string) ([]string, string, error) {
	if sudo := h.sudoing.Load(); sudo != nil && *sudo != nil {
		return (*sudo)(ctx, h.config, argv)
	}
	return append([]string{"sudo", "-n"}, argv[1:]...), "", nil
}

// Environment of a program run for the profile of the settings, the variables of this machine alone before Spawning named how it is made
func (h *Packages) spawned(cfg *config.Config) map[string]string {
	if env := h.spawning.Load(); env != nil && *env != nil {
		return (*env)(cfg, nil)
	}
	return proc.Machine()
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (h *Packages) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

// Declarations by name: a name declared twice, a package a user sees without the words it is listed with, and a package readied that
// none declares being mistakes of the code
func (h *Packages) index() (map[string]*Package, map[string]*Extra) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byName != nil {
		return h.byName, h.extras
	}
	byName, extras := map[string]*Package{}, map[string]*Extra{}
	for _, p := range h.Registry.Packages() {
		if p.Name == "" {
			panic("packages: a package has no name")
		}
		if _, taken := byName[p.Name]; taken {
			panic("packages: package " + p.Name + " is declared twice")
		}
		if !p.Internal && (p.About == "" || p.Feature == "") {
			panic("packages: package " + p.Name + " is missing its description or its feature")
		}
		byName[p.Name] = &p
	}
	for _, e := range h.Registry.Extras() {
		e.Name = extraKey(e.Name)
		if _, taken := extras[e.Name]; taken {
			panic("packages: extra " + e.Name + " is declared twice")
		}
		if e.Title == "" || e.About == "" || e.Feature == "" {
			panic("packages: extra " + e.Name + " is missing its title, its description or its feature")
		}
		extras[e.Name] = &e
	}
	settled := Settles{}
	h.Registry.settles(settled)
	for name := range settled {
		if _, declared := byName[name]; !declared {
			panic("packages: package " + name + " is readied but nothing declares it")
		}
	}
	h.byName, h.extras, h.settled = byName, extras, settled
	return byName, extras
}

// What readies a package once a user installed it, nil for one that needs nothing more
func (h *Packages) settleOf(name string) Settle {
	h.index()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.settled[name]
}

// Declaration of a package
func (h *Packages) Package(name string) (*Package, error) {
	byName, _ := h.index()
	if p, ok := byName[name]; ok {
		return p, nil
	}
	return nil, &UnknownError{Name: name}
}

// Names of every declared package, sorted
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

// A name no declaration carries
type UnknownError struct{ Name string }

func (e *UnknownError) Error() string {
	return "No icebath feature needs a program called " + e.Name + "."
}

// Packages of the names with the ones each needs on the target ahead of it, refusing a cycle
func (h *Packages) walk(names []string, target string) ([]*Package, error) {
	seen := map[string]bool{}
	var order []*Package
	var visit func(name string, chain []string) error
	visit = func(name string, chain []string) error {
		if slices.Contains(chain, name) {
			return fmt.Errorf("These programs depend on each other in a circle: %s.", strings.Join(append(slices.Clone(chain), name), " → "))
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

// Folder icebath keeps its machine wide state in
func (h *Packages) dir() string {
	return h.config.Dir()
}

// Store of this process: the one ICEBATH_RUNTIME_DIR names, otherwise tools under the config folder
func (h *Packages) storeRoot() string {
	if override := os.Getenv(RuntimeDirEnv); override != "" {
		if abs, err := filepath.Abs(override); err == nil {
			return abs
		}
		return override
	}
	return filepath.Join(h.dir(), "tools")
}

// Downloads not finished yet, kept to resume
func (h *Packages) partials() string {
	return filepath.Join(h.dir(), "cache", "partials")
}

// Cache uv keeps its downloads and builds in, shared by every environment
func (h *Packages) uvCache() string {
	return filepath.Join(h.dir(), "cache", "uv")
}

// Folders of what the package manager fetched and built, which it fetches and builds again when asked: the store of programs, the
// downloads not finished, the cache of uv, the indexes of Termux's repository and the environments of the Python sets. The pins and the
// choices stay with the settings
func (h *Packages) Fetched() []string {
	return []string{h.storeRoot(), h.partials(), h.uvCache(), h.termuxCache(), h.extrasRoot()}
}

// State of the package manager every profile of the machine shares, as it shares the programs: the pins, which decide the one copy of each
// program the store keeps, the Python sets' environments and their packages worked out for the pinned Python
func (h *Packages) stateDir() string {
	return filepath.Join(h.dir(), "packages")
}
